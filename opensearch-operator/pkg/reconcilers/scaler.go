package reconcilers

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/utils/ptr"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/services"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/util"
	appsv1 "k8s.io/api/apps/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	scalerReconcilerName        = "scaler"
	drainStartedConditionPrefix = "drainStarted:"
	drainStalledCondition       = "DrainStalled"
	// reasonConditionPrefix carries why a scale-down is Blocked, or what OpenSearch
	// said when asked why a stalled drain is not moving.
	reasonConditionPrefix = "reason:"
	// holdConditionPrefix names the node pool a scale-down is waiting on.
	holdConditionPrefix = "waitingForNodePool:"
	scaleFromCondition  = "from:"
	scaleToCondition    = "to:"
	// drainStallWarningAfter is how long a scale-down drain may wait with no
	// observed emptiness before a Warning event and DrainStalled condition are
	// recorded. The drain itself is not aborted.
	drainStallWarningAfter = 15 * time.Minute
	// drainPollInterval is the fixed cadence for waiting on a scale-down drain
	drainPollInterval = 15 * time.Second
	// maxReasonLength keeps an allocation explanation from bloating the status.
	maxReasonLength = 512
)

type ScalerReconciler struct {
	client            k8s.K8sClient
	ctx               context.Context
	recorder          record.EventRecorder
	reconcilerContext *ReconcilerContext
	instance          *opensearchv1.OpenSearchCluster
	ReconcilerOptions
}

func NewScalerReconciler(
	client client.Client,
	ctx context.Context,
	recorder record.EventRecorder,
	reconcilerContext *ReconcilerContext,
	instance *opensearchv1.OpenSearchCluster,
	opts ...ReconcilerOption,
) *ScalerReconciler {
	options := ReconcilerOptions{}
	options.apply(opts...)
	return &ScalerReconciler{
		client:            k8s.NewK8sClient(client, ctx, reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", scalerReconcilerName))),
		ctx:               ctx,
		recorder:          recorder,
		reconcilerContext: reconcilerContext,
		instance:          instance,
		ReconcilerOptions: options,
	}
}

func (r *ScalerReconciler) Name() string { return scalerReconcilerName }

func (r *ScalerReconciler) Reconcile() (ctrl.Result, error) {
	results := &reconciler.CombinedResult{}
	lg := log.FromContext(r.ctx)

	upgradeInProgress := r.instance.Status.Version != "" && r.instance.Status.Version != r.instance.Spec.General.Version

	// One client serves the sweep and the stale-exclusion cleanup: creating it
	// pings the cluster and fetches GET /, so it is only built when a step runs.
	runSweep := r.instance.Status.Initialized
	runCleanup := !upgradeInProgress && r.instance.Spec.ConfMgmt.SmartScaler
	var clusterClient *services.OsClusterClient
	if runSweep || runCleanup {
		var clientErr error
		clusterClient, clientErr = util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
		if clientErr != nil {
			lg.V(1).Info("skipping voting config exclusion sweep and stale exclusion cleanup: cannot create OpenSearch client", "error", clientErr.Error())
			clusterClient = nil
		}
	}

	// Voting-config exclusions are cluster-wide and survive a failed reconcile;
	// clear the ones no in-flight master removal owns any more.
	if runSweep && clusterClient != nil {
		r.sweepVotingConfigExclusions(clusterClient)
	}

	// Skip replica scaling while an upgrade is changing versions — mirrors the
	// rolling-restart guard so scaler and upgrader do not delete pods at once.
	// Cleanup of entirely removed node pools still runs below.
	if !upgradeInProgress {
		// Clean stale allocation exclusions (e.g. from a failed RemoveExcludeNodeHost after scale-down or upgrade).
		// CleanStaleExclusionList itself skips when a scale-down drain is in progress.
		if runCleanup && clusterClient != nil {
			if res, cleanupErr := util.CleanStaleExclusionList(r.client, r.instance, clusterClient, lg); cleanupErr != nil {
				return ctrl.Result{}, cleanupErr
			} else if res.Requeue {
				return res, nil
			}
		}

		// Accumulate requeue across all pools — previously only the last pool's
		// value was kept, so a drain on a non-last pool failed to short-circuit
		// the main reconcile chain before upgrade/restart.
		for _, nodePool := range r.instance.Spec.NodePools {
			requeue, poolErr := r.reconcileNodePool(&nodePool)
			results.Combine(scalerResult(requeue), poolErr)
		}
	} else {
		lg.V(1).Info("Upgrade in progress, skipping replica scaling")
	}

	// Check readiness of current NodePools before cleaning up old node pools.
	// Cleanup of removed pools must happen even during upgrades so that
	// deleted node pools do not linger.
	ready, unreadyPool, err := r.nodePoolsReady()
	if err != nil {
		results.Combine(&ctrl.Result{}, err)
	} else if !ready {
		// Not all node pools are ready yet: skip cleanup and retry later. Deliberately
		// RequeueAfter-only (no Requeue=true) so the main chain still runs the upgrade
		// and rolling-restart reconcilers, which own recovery of stuck pods (issue #1531).
		// A dropped pool is not cleaned up on this pass. Record the hold so the wait
		// shows up in status and events.
		if holdErr := r.recordRemovedPoolHolds(unreadyPool); holdErr != nil {
			results.Combine(&ctrl.Result{}, holdErr)
		}
		results.Combine(&ctrl.Result{RequeueAfter: drainPollInterval}, nil)
	} else {
		// Clean up old node pools (all current nodePools are ready)
		r.cleanupStatefulSets(results)
	}

	return results.Result, results.Err
}

// scalerResult turns a pool's requeue into a result. A drain is polled at a fixed
// cadence. controller-runtime drops RequeueAfter whenever an error comes with it,
// so real error retries still back off.
func scalerResult(requeue bool) *ctrl.Result {
	if !requeue {
		return &ctrl.Result{}
	}
	return &ctrl.Result{Requeue: true, RequeueAfter: drainPollInterval}
}

func (r *ScalerReconciler) reconcileNodePool(nodePool *opensearchv1.NodePool) (bool, error) {
	currentSts, err := r.client.GetStatefulSet(builders.StsName(r.instance, nodePool), r.instance.Namespace)
	if err != nil {
		return false, err
	}
	return r.reconcileReplicas(nodePool, currentSts)
}

// reconcileReplicas moves the StatefulSet of nodePool towards nodePool.Replicas. A
// node pool that was removed from the spec comes through here too, asking for zero.
func (r *ScalerReconciler) reconcileReplicas(nodePool *opensearchv1.NodePool, currentSts appsv1.StatefulSet) (bool, error) {
	lg := log.FromContext(r.ctx)
	smartScaler := r.instance.Spec.ConfMgmt.SmartScaler
	isMaster := helpers.HasManagerRole(nodePool)

	readyReplicas, err := helpers.ReadyReplicasForNodePool(r.client, r.instance, nodePool)
	if err != nil {
		return false, err
	}
	currentSts.Status.ReadyReplicas = readyReplicas

	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Running",
		Description: nodePool.Component,
	}
	comp := r.instance.Status.ComponentsStatus
	currentStatus, found := helpers.FindFirstPartial(comp, componentStatus, helpers.GetByDescriptionAndComponent)

	// decreaseOneNode already shrank the StatefulSet past the Drained target, and only
	// the OpenSearch cleanup (allocation / voting-config exclusions) failed or had to
	// wait for the node to leave. Finish that first, whether or not more nodes are
	// still to go, so the next node is not excluded while this one is still listed.
	if found && currentStatus.Status == "Drained" {
		target := scalerTargetNodeName(currentStatus.Conditions)
		if target != "" && target == helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas) {
			return r.finishDecreaseCleanup(currentStatus, currentSts, nodePool.Component, nil, smartScaler, isMaster, target)
		}
	}

	desireReplicaDiff := *currentSts.Spec.Replicas - nodePool.Replicas
	if desireReplicaDiff == 0 {
		// If a scaling operation was started before for this nodePool
		if found {
			if currentStatus.Status == "Excluded" || currentStatus.Status == "Drained" {
				target := scalerTargetNodeName(currentStatus.Conditions)
				// A Drained status written by an older operator has no target. The removed
				// node is the first ordinal past the StatefulSet. If it is still excluded, the
				// shrink already happened and a no-wait clear would put a leaving voter back
				// into the voting configuration. Otherwise the scale-down was reverted.
				if currentStatus.Status == "Drained" && target == "" && isMaster {
					removedName := helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas)
					pendingCleanup, excludeErr := r.votingConfigExcludes(removedName)
					if excludeErr != nil {
						return r.keepScaleDownStatus(nodePool.Component, excludeErr, "failed to read voting config exclusions")
					}
					if pendingCleanup {
						return r.finishDecreaseCleanup(currentStatus, currentSts, nodePool.Component, nil, smartScaler, isMaster, removedName)
					}
				}
				// Otherwise the scale-down was reverted before the target was removed.
				return r.cancelDecrease(currentStatus, nodePool.Component, target, isMaster)
			}
			err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
				if currentSts.Status.ReadyReplicas != nodePool.Replicas {
					// Change the status to waiting while the pods are coming up or getting deleted
					componentStatus.Status = "Waiting"
					componentStatus.Conditions = scaleRangeOf(currentStatus.Conditions)
					instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
				} else {
					// Scaling operation is completed, remove the status
					instance.Status.ComponentsStatus = helpers.RemoveIt(currentStatus, instance.Status.ComponentsStatus)
				}
			})
			if err != nil {
				lg.Error(err, "failed to update status")
				return false, err
			}
		}
		return false, nil
	}

	// A scale-down must not take a member out while any node pool already has a
	// pod down, whatever took it down: a rolling restart or upgrade mid-cycle, a
	// node failure, or a pod the scaler itself just removed that is still
	// terminating. This is the reverse direction of #1572, which stops the
	// rolling restart from deleting a pod while a scaled-down one is leaving; the
	// scaler runs before the restart in the chain and had no gate of its own.
	// The gate covers starting a scale-down, continuing a drain and shrinking a
	// drained pool. The drain is held too: drainNode reactivates shard allocation,
	// which undoes the primaries-only freeze a restart in flight relies on, and its
	// Requeue=true would starve the restart reconciler that has to bring the pod
	// back. Scale-up stays unguarded because adding capacity never removes a
	// member and is a way to recover a degraded cluster.
	// Deliberately return without Requeue: the upgrade and rolling-restart
	// reconcilers run after the scaler and own the recovery of stuck pods (issue
	// #1531), so Requeue=true would wait forever on a pool only they can make
	// ready again. Reconcile() still polls via the nodePoolsReady() check.
	scalingDown := desireReplicaDiff > 0 || currentStatus.Status == "Excluded" || currentStatus.Status == "Drained"
	if scalingDown {
		unreadyPool, err := r.unreadyNodePool()
		if err != nil {
			return false, err
		}
		if unreadyPool != "" {
			lg.Info(fmt.Sprintf("Group: %s, holding scale-down while node pool %s has a pod that is not ready", nodePool.Component, unreadyPool))
			if !found {
				currentStatus = componentStatus
				currentStatus.Status = "Waiting"
			}
			return false, r.recordHold(currentStatus, nodePool.Component, unreadyPool)
		}
	}
	if found && conditionWithPrefix(currentStatus.Conditions, holdConditionPrefix) != "" {
		if currentStatus, err = r.releaseHold(currentStatus, nodePool.Component); err != nil {
			return false, err
		}
	}

	// 'Running' means a scaling operation has begun, 'Waiting' that pods were still coming
	// up or going away, and 'Blocked' that the last check found the node can't go yet. If
	// the user changed replicas in any of those states, start over from the new count.
	if !found || currentStatus.Status == "Running" || currentStatus.Status == "Waiting" || currentStatus.Status == "Blocked" {
		if desireReplicaDiff < 0 {
			return r.increaseNodes(currentStatus, currentSts, nodePool)
		}
		return r.startDecrease(currentStatus, found, currentSts, nodePool)
	}
	if currentStatus.Status == "Excluded" {
		err := r.drainNode(currentStatus, currentSts, nodePool.Component)
		return true, err
	}
	if currentStatus.Status == "Drained" {
		// With SmartScaler off a master-eligible pool only went through the voting
		// step, so its shards are still on the node. Check again right before it goes.
		if !smartScaler && helpers.HasDataRole(nodePool) {
			target := scalerTargetNodeName(currentStatus.Conditions)
			if target == "" {
				target = helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas-1)
			}
			blocker, err := r.scaleDownBlocker(target, false)
			if err != nil {
				return true, err
			}
			if blocker != nil {
				return false, r.blockDecrease(currentStatus, true, nodePool.Component, target, *blocker)
			}
		}
		return r.decreaseOneNode(currentStatus, currentSts, nodePool.Component, smartScaler, isMaster)
	}
	return false, nil
}

// increaseNodes sets the StatefulSet straight to the requested size. Node pool pods
// are managed in parallel, so the new ones all start in the same pass.
func (r *ScalerReconciler) increaseNodes(currentStatus opensearchv1.ComponentStatus, currentSts appsv1.StatefulSet, nodePool *opensearchv1.NodePool) (bool, error) {
	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	from := *currentSts.Spec.Replicas
	to := nodePool.Replicas

	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Running",
		Description: nodePool.Component,
		Conditions:  scaleRangeConditions(from, to),
	}
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to update status")
		lg.Error(err, "failed to update status")
		return true, err
	}

	r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Scaling node pool %s up from %d to %d replicas", nodePool.Component, from, to)
	currentSts.Spec.Replicas = ptr.To(to)
	if _, err := r.client.ReconcileResource(&currentSts, reconciler.StatePresent); err != nil {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to scale node pool %s up to %d replicas", nodePool.Component, to)
		return true, err
	}
	lg.Info(fmt.Sprintf("Group: %s, scaled up from %d to %d replicas", nodePool.Component, from, to))
	return false, nil
}

// startDecrease begins removing the highest ordinal of the pool once the node can
// go. With SmartScaler on, its drain has to be able to finish at all. With it off,
// the node must not hold a shard the rest of the cluster lacks.
func (r *ScalerReconciler) startDecrease(currentStatus opensearchv1.ComponentStatus, found bool, currentSts appsv1.StatefulSet, nodePool *opensearchv1.NodePool) (bool, error) {
	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	smartScaler := r.instance.Spec.ConfMgmt.SmartScaler
	isMaster := helpers.HasManagerRole(nodePool)
	target := helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas-1)

	if helpers.HasDataRole(nodePool) {
		blocker, err := r.scaleDownBlocker(target, smartScaler)
		if err != nil {
			lg.Error(err, fmt.Sprintf("failed to check whether node %s can be removed", target))
			return false, err
		}
		if blocker != nil {
			return false, r.blockDecrease(currentStatus, found, nodePool.Component, target, *blocker)
		}
	}

	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Running",
		Description: nodePool.Component,
	}
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to update status")
		lg.Error(err, "failed to update status")
		return true, err
	}

	// Master-eligible nodes always go through the exclude/drain path so we can
	// apply voting-config exclusions before permanently removing a voter.
	// Data-only nodes without SmartScaler are removed immediately.
	if !smartScaler && !isMaster {
		lg.Info(fmt.Sprintf("SmartScaler is disabled, removing node %s from nodegroup %s without draining", target, nodePool.Component))
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "SmartScaler is disabled: removing node %s from node pool %s without draining", target, nodePool.Component)
		return r.decreaseOneNode(componentStatus, currentSts, nodePool.Component, false, false)
	}
	return true, r.excludeNode(componentStatus, currentSts, nodePool.Component, isMaster)
}

// scaleDownBlocker returns why nodeName can't be removed yet, or nil. Nothing is
// posted to the cluster here, so a failed check leaves nothing to undo.
func (r *ScalerReconciler) scaleDownBlocker(nodeName string, smartScaler bool) (*services.ScaleDownBlocker, error) {
	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		return nil, err
	}
	if smartScaler {
		return services.CheckDrainFeasible(r.ctx, clusterClient, nodeName)
	}
	shard, found, err := services.LastCopyOnNode(clusterClient, nodeName)
	if err != nil || !found {
		return nil, err
	}
	return &services.ScaleDownBlocker{Reason: fmt.Sprintf(
		"node %s holds the only started copy of %s[%s], and with SmartScaler disabled it would be removed without moving it. Enable spec.confMgmt.smartScaler or add replicas",
		nodeName, shard.Index, shard.Shard)}, nil
}

// blockDecrease records that the pool can't shrink yet. Every pass checks again,
// so fixing the cause lets the scale-down continue on its own. One Warning event
// goes out each time the reason changes.
func (r *ScalerReconciler) blockDecrease(currentStatus opensearchv1.ComponentStatus, found bool, nodePoolGroupName, target string, blocker services.ScaleDownBlocker) error {
	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	conditions := []string{target, reasonConditionPrefix + blocker.Reason}
	if found && currentStatus.Status == "Blocked" && drainConditionsEqual(currentStatus.Conditions, conditions) {
		return nil
	}
	lg.Info(fmt.Sprintf("Group: %s, not removing node %s: %s", nodePoolGroupName, target, blocker.String()))
	r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Not removing node %s from node pool %s: %s", target, nodePoolGroupName, blocker.String())
	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Blocked",
		Description: nodePoolGroupName,
		Conditions:  conditions,
	}
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		lg.Error(err, "failed to update status")
	}
	return err
}

// recordHold makes a held scale-down visible: the status names the pool it waits
// on, and a Normal event goes out when the hold starts or moves to another pool.
func (r *ScalerReconciler) recordHold(currentStatus opensearchv1.ComponentStatus, nodePoolGroupName, unreadyPool string) error {
	hold := holdConditionPrefix + unreadyPool
	if slices.Contains(currentStatus.Conditions, hold) {
		return nil
	}
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Holding scale-down of node pool %s until every pod of node pool %s is ready", nodePoolGroupName, unreadyPool)
	held := currentStatus
	held.Conditions = append(withoutConditionPrefix(currentStatus.Conditions, holdConditionPrefix), hold)
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, held, instance.Status.ComponentsStatus)
	})
	if err != nil {
		log.FromContext(r.ctx).Error(err, "failed to update status")
	}
	return err
}

// releaseHold drops the hold condition once every pool is ready again and returns
// the status the scale-down carries on from.
func (r *ScalerReconciler) releaseHold(currentStatus opensearchv1.ComponentStatus, nodePoolGroupName string) (opensearchv1.ComponentStatus, error) {
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	released := currentStatus
	released.Conditions = withoutConditionPrefix(currentStatus.Conditions, holdConditionPrefix)
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, released, instance.Status.ComponentsStatus)
	})
	if err != nil {
		log.FromContext(r.ctx).Error(err, "failed to update status")
		return currentStatus, err
	}
	r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Resuming scale-down of node pool %s", nodePoolGroupName)
	return released, nil
}

func (r *ScalerReconciler) decreaseOneNode(currentStatus opensearchv1.ComponentStatus, currentSts appsv1.StatefulSet, nodePoolGroupName string, smartDecrease bool, isMaster bool) (bool, error) {
	lg := log.FromContext(r.ctx)
	*currentSts.Spec.Replicas--
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	lastReplicaNodeName := helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas)

	// Verify that the node being removed is the same one that was excluded/drained
	if targetNodeName := scalerTargetNodeName(currentStatus.Conditions); targetNodeName != "" {
		if lastReplicaNodeName != targetNodeName {
			lg.Info(fmt.Sprintf("Group: %s, Target node %s does not match last replica %s, resetting to Running", nodePoolGroupName, targetNodeName, lastReplicaNodeName))
			*currentSts.Spec.Replicas++
			componentStatus := opensearchv1.ComponentStatus{
				Component:   "Scaler",
				Status:      "Running",
				Description: nodePoolGroupName,
			}
			err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
				instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
			})
			if err != nil {
				lg.Error(err, "failed to update status")
			}
			return true, fmt.Errorf("target node mismatch during decrease: excluded/drained %s but would remove %s, reset to Running", targetNodeName, lastReplicaNodeName)
		}
	}

	var clusterClient *services.OsClusterClient
	if smartDecrease || isMaster {
		var err error
		clusterClient, err = util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
		if err != nil {
			*currentSts.Spec.Replicas++
			lg.Error(err, "failed to create os client")
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to create os client before removing node %s", lastReplicaNodeName)
			return true, err
		}
	}

	if isMaster {
		// Voting exclusions are cluster-wide and can be cleared underneath us (e.g. by
		// cancelDecrease on another pool); re-apply right before shrinking so a voter is
		// never removed. Idempotent for an already-excluded node.
		if err := services.AddVotingConfigExclusion(clusterClient, lg, lastReplicaNodeName); err != nil {
			*currentSts.Spec.Replicas++
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to add voting config exclusion for %s", lastReplicaNodeName)
			return true, err
		}
	}

	if smartDecrease {
		// Drained is persisted on the CR; allocation exclusions are only transient
		// cluster settings. Re-check emptiness before shrinking so a lost exclusion
		// cannot delete a node that still holds data.
		nodeNotEmpty, err := services.HasShardsOnNode(clusterClient, lastReplicaNodeName)
		if err != nil {
			*currentSts.Spec.Replicas++
			lg.Error(err, "failed to verify node is empty before scale-down")
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to verify node %s is empty before scale-down", lastReplicaNodeName)
			return true, err
		}
		if nodeNotEmpty {
			*currentSts.Spec.Replicas++
			lg.Info(fmt.Sprintf("Group: %s, Node %s still has shards after drain, resetting to Excluded", nodePoolGroupName, lastReplicaNodeName))
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Node %s still has shards after being marked drained; re-excluding and waiting", lastReplicaNodeName)
			if _, excludeErr := services.AppendExcludeNodeHost(clusterClient, lg, lastReplicaNodeName); excludeErr != nil {
				lg.Error(excludeErr, fmt.Sprintf("failed to re-apply exclusion for node %s", lastReplicaNodeName))
			}
			startedAt, ok := drainStartedAt(currentStatus.Conditions)
			if !ok {
				startedAt = time.Now().UTC()
			}
			stalled := drainHasStalled(startedAt, time.Now().UTC(), drainStallWarningAfter)
			componentStatus := opensearchv1.ComponentStatus{
				Component:   "Scaler",
				Status:      "Excluded",
				Description: nodePoolGroupName,
				Conditions:  scalerDrainConditions(lastReplicaNodeName, startedAt, stalled, ""),
			}
			if err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
				instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
			}); err != nil {
				lg.Error(err, "failed to update status")
				return true, err
			}
			return true, nil
		}
	}

	r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Removing node %s from node pool %s", lastReplicaNodeName, nodePoolGroupName)
	_, err := r.client.ReconcileResource(&currentSts, reconciler.StatePresent)
	if err != nil {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to remove node %s from node pool %s", lastReplicaNodeName, nodePoolGroupName)
		lg.Error(err, fmt.Sprintf("failed to remove node %s", lastReplicaNodeName))
		return true, err
	}
	lg.Info(fmt.Sprintf("Group: %s, Removed node %s", nodePoolGroupName, lastReplicaNodeName))

	if !smartDecrease && !isMaster {
		err = r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
			instance.Status.ComponentsStatus = helpers.RemoveIt(currentStatus, instance.Status.ComponentsStatus)
		})
		if err != nil {
			lg.Error(err, "failed to update status")
			return false, err
		}
		return false, nil
	}

	return r.finishDecreaseCleanup(currentStatus, currentSts, nodePoolGroupName, clusterClient, smartDecrease, isMaster, lastReplicaNodeName)
}

// finishDecreaseCleanup removes allocation and voting-config exclusions after the
// StatefulSet has already been shrunk. The scaler component status is dropped
// only after a successful voting-config clear (for masters) so a failed clear
// is retried on the next reconcile instead of accumulating exclusions.
func (r *ScalerReconciler) finishDecreaseCleanup(currentStatus opensearchv1.ComponentStatus, currentSts appsv1.StatefulSet, nodePoolGroupName string, clusterClient *services.OsClusterClient, smartDecrease bool, isMaster bool, lastReplicaNodeName string) (bool, error) {
	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}

	if lastReplicaNodeName == "" {
		lastReplicaNodeName = helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas)
	}

	if clusterClient == nil && (smartDecrease || isMaster) {
		var err error
		clusterClient, err = util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
		if err != nil {
			lg.Error(err, "failed to create os client")
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to create os client after removing node %s", lastReplicaNodeName)
			if isMaster {
				return true, err
			}
		}
	}

	if isMaster && clusterClient != nil {
		// The StatefulSet was just shrunk, so the pod is normally still terminating.
		// A waiting clear issued now would sit on OpenSearch's 30s wait_for_removal
		// deadline (the client deadline as well) and fail; keep the Drained status
		// and come back once the node has left the cluster.
		cleared, clearErr := services.ClearVotingConfigExclusionsIfNodeGone(clusterClient, lg, lastReplicaNodeName)
		if clearErr != nil {
			lg.Error(clearErr, fmt.Sprintf("failed to clear voting config exclusions after removing %s", lastReplicaNodeName))
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to clear voting config exclusions - Group-%s , node  %s", nodePoolGroupName, lastReplicaNodeName)
			return true, clearErr
		}
		if !cleared {
			lg.Info(fmt.Sprintf("Group: %s, deferring voting config exclusion clear for %s until every excluded node has left the cluster", nodePoolGroupName, lastReplicaNodeName))
			return true, nil
		}
	}

	if clusterClient != nil && smartDecrease {
		success, removeErr := services.RemoveExcludeNodeHost(clusterClient, lg, lastReplicaNodeName)
		if !success || removeErr != nil {
			lg.Error(removeErr, fmt.Sprintf("failed to remove exclude node %s", lastReplicaNodeName))
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to remove node exclude - Group-%s , node  %s", nodePoolGroupName, lastReplicaNodeName)
		}
	}

	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.RemoveIt(currentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		lg.Error(err, "failed to update status")
		return true, err
	}
	return false, nil
}

// cancelDecrease undoes a scale-down that was reverted before its target node was
// removed: the node stays, so it must hold shards and vote again.
func (r *ScalerReconciler) cancelDecrease(currentStatus opensearchv1.ComponentStatus, nodePoolGroupName, targetNodeName string, isMaster bool) (bool, error) {
	lg := log.FromContext(r.ctx)
	if targetNodeName != "" || isMaster {
		clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
		if err != nil {
			return r.keepScaleDownStatus(nodePoolGroupName, err, "failed to create os client")
		}
		if targetNodeName != "" {
			if _, err := services.RemoveExcludeNodeHost(clusterClient, lg, targetNodeName); err != nil {
				return r.keepScaleDownStatus(nodePoolGroupName, err, fmt.Sprintf("failed to remove allocation exclusion for %s", targetNodeName))
			}
		}
		if isMaster {
			// wait_for_removal=false: the node is staying, so a waiting clear would never
			// finish. The DELETE drops every exclusion, including voters that are already
			// past their StatefulSet shrink and will not be posted again by decreaseOneNode.
			// Read those names first and re-add them after the clear.
			excluded, err := services.GetVotingConfigExclusions(clusterClient)
			if err != nil {
				return r.keepScaleDownStatus(nodePoolGroupName, err, "failed to read voting config exclusions")
			}
			keep, err := r.votingExclusionsToKeep(targetNodeName, excluded)
			if err != nil {
				return r.keepScaleDownStatus(nodePoolGroupName, err, "failed to list voting config exclusions to keep")
			}
			if err := clusterClient.ClearVotingConfigExclusions(r.ctx, false); err != nil {
				return r.keepScaleDownStatus(nodePoolGroupName, err, fmt.Sprintf("failed to clear voting config exclusions for %s", targetNodeName))
			}
			// The no-wait DELETE has already dropped every exclusion. Returning the error stops the reconcile here
			// so a rolling restart cannot delete a pod before these voters are excluded again. The workqueue retries.
			if err := r.reapplyLeavingVotingExclusions(clusterClient, keep); err != nil {
				lg.Error(err, "failed to re-apply voting config exclusions for nodes still being removed")
				return false, err
			}
		}
	}
	lg.Info(fmt.Sprintf("Group: %s, scale-down reverted, keeping node %s", nodePoolGroupName, targetNodeName))
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.RemoveIt(currentStatus, instance.Status.ComponentsStatus)
	})
	return false, err
}

// keepScaleDownStatus handles a failed cluster call on a reverted scale-down. It
// keeps the status and returns no error: an error would stop the reconcile chain
// before the rolling restart that recovers stuck pods. The next pass retries.
func (r *ScalerReconciler) keepScaleDownStatus(nodePoolGroupName string, err error, what string) (bool, error) {
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	log.FromContext(r.ctx).Error(err, what+", keeping the scale-down status to retry")
	r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Group-%s . %s, will retry", nodePoolGroupName, what)
	return false, nil
}

// votingConfigExcludes reports whether nodeName is on the voting-config exclusion list.
func (r *ScalerReconciler) votingConfigExcludes(nodeName string) (bool, error) {
	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		return false, err
	}
	excluded, err := services.GetVotingConfigExclusions(clusterClient)
	if err != nil {
		return false, err
	}
	for _, name := range excluded {
		if name == nodeName {
			return true, nil
		}
	}
	return false, nil
}

// votingExclusionsToKeep is the set of exclusion names a cluster-wide no-wait clear
// must restore: names already on the list, scaler targets still marked Excluded or
// Drained, and terminating master or bootstrap pods. stayingNode is omitted because
// that scale-down was reverted and the node has to vote again.
func (r *ScalerReconciler) votingExclusionsToKeep(stayingNode string, alreadyExcluded []string) ([]string, error) {
	seen := make(map[string]bool, len(alreadyExcluded))
	var names []string
	add := func(name string) {
		if name == "" || name == stayingNode || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, name := range alreadyExcluded {
		add(name)
	}
	for _, cs := range r.instance.Status.ComponentsStatus {
		if cs.Component == "Scaler" && (cs.Status == "Excluded" || cs.Status == "Drained") {
			add(scalerTargetNodeName(cs.Conditions))
		}
	}
	pods, err := r.client.ListPods(&client.ListOptions{
		Namespace:     r.instance.Namespace,
		LabelSelector: labels.SelectorFromSet(map[string]string{helpers.ClusterLabel: r.instance.Name}),
	})
	if err != nil {
		return nil, err
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil {
			continue
		}
		role := pod.Labels["opensearch.role"]
		if role == "master" || role == "cluster_manager" || pod.Name == builders.BootstrapPodName(r.instance) {
			add(pod.Name)
		}
	}
	return names, nil
}

// reapplyLeavingVotingExclusions posts exclusions again for nodes that are still
// being removed. A live member that nothing is removing is left off the list so
// the no-wait clear can put it back into the voting configuration.
func (r *ScalerReconciler) reapplyLeavingVotingExclusions(clusterClient *services.OsClusterClient, names []string) error {
	lg := log.FromContext(r.ctx)
	for _, name := range names {
		dangling, err := r.isDanglingVotingExclusion(name)
		if err != nil {
			return err
		}
		if dangling {
			continue
		}
		if err := services.AddVotingConfigExclusion(clusterClient, lg, name); err != nil {
			return err
		}
	}
	return nil
}

func (r *ScalerReconciler) excludeNode(currentStatus opensearchv1.ComponentStatus, currentSts appsv1.StatefulSet, nodePoolGroupName string, isMaster bool) error {
	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}

	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		lg.Error(err, "failed to create os client")
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to create os client for scaling")
		return err
	}
	// -----  Now start remove node ------
	lastReplicaNodeName := helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas-1)

	// Master-eligible nodes must leave the voting configuration before they are stopped.
	if isMaster {
		if err := services.AddVotingConfigExclusion(clusterClient, lg, lastReplicaNodeName); err != nil {
			lg.Error(err, fmt.Sprintf("failed to add voting config exclusion for node %s", lastReplicaNodeName))
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to add voting config exclusion for %s", lastReplicaNodeName)
			return err
		}
	}

	// With SmartScaler off a master-eligible node is only removed from the voting
	// configuration; the user opted out of moving its shards first.
	excluded := true
	if r.instance.Spec.ConfMgmt.SmartScaler {
		excluded, err = services.AppendExcludeNodeHost(clusterClient, lg, lastReplicaNodeName)
		if err != nil {
			lg.Error(err, fmt.Sprintf("failed to exclude node %s", lastReplicaNodeName))
			return err
		}
	}
	if excluded {
		componentStatus := opensearchv1.ComponentStatus{
			Component:   "Scaler",
			Status:      "Excluded",
			Description: nodePoolGroupName,
			Conditions:  scalerDrainConditions(lastReplicaNodeName, time.Now().UTC(), false, ""),
		}
		if r.instance.Spec.ConfMgmt.SmartScaler {
			r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Draining node %s of node pool %s: excluded it from shard allocation", lastReplicaNodeName, nodePoolGroupName)
		} else {
			r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Excluded node %s of node pool %s from the voting configuration. SmartScaler is disabled, so its shards are not drained", lastReplicaNodeName, nodePoolGroupName)
		}
		lg.Info(fmt.Sprintf("Group: %s, Excluded node: %s", nodePoolGroupName, lastReplicaNodeName))
		err = r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
			instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
		})
		if err != nil {
			lg.Error(err, "failed to update status")
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to update operator status")
			return err
		}

		return err
	}

	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Running",
		Description: nodePoolGroupName,
	}
	r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Could not exclude node %s of node pool %s from shard allocation, will retry", lastReplicaNodeName, nodePoolGroupName)
	lg.Info(fmt.Sprintf("Group: %s, Failed to exclude node: %s", nodePoolGroupName, lastReplicaNodeName))
	err = r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Group-%s . failed to remove node exclude %s", nodePoolGroupName, lastReplicaNodeName)
		lg.Error(err, "failed to update status")
		return err
	}

	return err
}

func (r *ScalerReconciler) drainNode(currentStatus opensearchv1.ComponentStatus, currentSts appsv1.StatefulSet, nodePoolGroupName string) error {
	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}

	// Retrieve the target node name from the status conditions set during exclude phase
	var lastReplicaNodeName string
	if target := scalerTargetNodeName(currentStatus.Conditions); target != "" {
		lastReplicaNodeName = target
	} else {
		// Fallback for backwards compatibility
		lastReplicaNodeName = helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas-1)
	}

	// Verify the target node is still the last replica
	expectedNodeName := helpers.ReplicaHostName(currentSts, *currentSts.Spec.Replicas-1)
	if lastReplicaNodeName != expectedNodeName {
		lg.Info(fmt.Sprintf("Group: %s, Target node %s no longer matches last replica %s, resetting to Running", nodePoolGroupName, lastReplicaNodeName, expectedNodeName))
		componentStatus := opensearchv1.ComponentStatus{
			Component:   "Scaler",
			Status:      "Running",
			Description: nodePoolGroupName,
		}
		err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
			instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
		})
		if err != nil {
			lg.Error(err, "failed to update status")
		}
		return fmt.Errorf("target node mismatch during drain: excluded %s but last replica is %s, reset to Running", lastReplicaNodeName, expectedNodeName)
	}

	if !r.instance.Spec.ConfMgmt.SmartScaler {
		// Only master-eligible pools reach the drain with SmartScaler off, and
		// they are here for the voting-config exclusion alone: mark them Drained
		// without waiting for shards to move.
		lg.Info(fmt.Sprintf("Group: %s, SmartScaler is disabled, skipping shard drain for node %s", nodePoolGroupName, lastReplicaNodeName))
		return r.markDrained(currentStatus, lastReplicaNodeName, nodePoolGroupName, annotations)
	}

	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		return err
	}
	// Same reason as removeNodePool: the drain needs replica movement, which
	// allocation.enable=primaries blocks. Idempotent.
	if err := services.ReactivateShardAllocation(clusterClient); err != nil {
		lg.Error(err, "failed to reactivate shard allocation before draining")
		return err
	}
	shardsLeft, err := services.ShardsOnNode(clusterClient, lastReplicaNodeName)
	if err != nil {
		lg.Error(err, "failed to check shards on node")
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to check shards on node %s; not marking drained", lastReplicaNodeName)
		return err
	}
	if len(shardsLeft) > 0 {
		lg.Info(fmt.Sprintf("Group: %s, Waiting for node %s to drain", nodePoolGroupName, lastReplicaNodeName))
		if _, excludeErr := services.AppendExcludeNodeHost(clusterClient, lg, lastReplicaNodeName); excludeErr != nil {
			lg.Error(excludeErr, fmt.Sprintf("failed to re-apply exclusion for node %s during drain", lastReplicaNodeName))
		}
		return r.recordDrainWait(currentStatus, clusterClient, shardsLeft[0], lastReplicaNodeName, nodePoolGroupName, annotations)
	}

	return r.markDrained(currentStatus, lastReplicaNodeName, nodePoolGroupName, annotations)
}

// markDrained records that the target node may now be removed.
func (r *ScalerReconciler) markDrained(currentStatus opensearchv1.ComponentStatus, lastReplicaNodeName, nodePoolGroupName string, annotations map[string]string) error {
	lg := log.FromContext(r.ctx)
	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Drained",
		Description: nodePoolGroupName,
		Conditions:  []string{lastReplicaNodeName},
	}
	lg.Info(fmt.Sprintf("Group: %s, Node %s is drained", nodePoolGroupName, lastReplicaNodeName))
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		lg.Error(err, "failed to update status")
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler", "Failed to update operator status")
		return err
	}
	if r.instance.Spec.ConfMgmt.SmartScaler {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Node %s of node pool %s is drained", lastReplicaNodeName, nodePoolGroupName)
	}
	return nil
}

// unreadyNodePool returns the first node pool that should hold a scale-down, or
// "" when every pool is settled enough to remove a member. A pool still in the
// spec holds while any of its pods is not ready: a terminating pod is still a
// member, and upgrade or rolling restart can bring a down pod back. Those
// reconcilers only walk spec.nodePools. A pool already dropped from the spec
// holds while a pod is terminating, while extra pods from a shrink are still
// up, and while a pod is down if the cluster is red.
func (r *ScalerReconciler) unreadyNodePool() (string, error) {
	for i := range r.instance.Spec.NodePools {
		nodePool := &r.instance.Spec.NodePools[i]
		currentSts, err := r.client.GetStatefulSet(builders.StsName(r.instance, nodePool), r.instance.Namespace)
		if err != nil {
			return "", err
		}
		readyReplicas, err := helpers.ReadyReplicasForNodePool(r.client, r.instance, nodePool)
		if err != nil {
			return "", err
		}
		if readyReplicas != ptr.Deref(currentSts.Spec.Replicas, 1) {
			return nodePool.Component, nil
		}
	}
	removed, err := r.removedNodePools()
	if err != nil {
		return "", err
	}
	clusterRed := false
	healthChecked := false
	for i := range removed {
		holds, err := r.removedPoolHoldsScaleDown(&removed[i], &clusterRed, &healthChecked)
		if err != nil {
			return "", err
		}
		if holds {
			return removed[i].nodePool.Component, nil
		}
	}
	return "", nil
}

// removedPoolHoldsScaleDown reports whether a pool that is no longer in the spec
// should keep scale-down waiting. clusterRed and healthChecked cache one health
// read for the whole unreadyNodePool pass.
func (r *ScalerReconciler) removedPoolHoldsScaleDown(removed *removedNodePool, clusterRed, healthChecked *bool) (bool, error) {
	pods, err := helpers.ListPodsForNodePool(r.client, r.instance, &removed.nodePool)
	if err != nil {
		return false, err
	}
	ready := 0
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			return true, nil
		}
		if helpers.IsPodReady(pod) {
			ready++
		}
	}
	replicas := ptr.Deref(removed.sts.Spec.Replicas, 1)
	// Extra pods from a shrink still count as copies elsewhere until they go.
	if int32(len(pods)) > replicas {
		return true, nil
	}
	if int32(ready) == replicas {
		return false, nil
	}
	if !*healthChecked {
		red, err := r.clusterHealthIsRed()
		if err != nil {
			return false, err
		}
		*clusterRed = red
		*healthChecked = true
	}
	return *clusterRed, nil
}

// clusterHealthIsRed reports whether OpenSearch health is red. Empty health
// counts as red, so a down pod of a removed pool stays until health can be read.
func (r *ScalerReconciler) clusterHealthIsRed() (bool, error) {
	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		return false, err
	}
	health, err := clusterClient.GetClusterHealth()
	if err != nil {
		return false, err
	}
	return health.Status == string(opensearchv1.OpenSearchRedHealth) || health.Status == "", nil
}

// nodePoolsReady checks that all StatefulSets for current NodePools are fully
// available. When one is not, unreadyPool names it.
func (r *ScalerReconciler) nodePoolsReady() (bool, string, error) {
	lg := log.FromContext(r.ctx)
	for _, nodePool := range r.instance.Spec.NodePools {
		stsName := builders.StsName(r.instance, &nodePool)
		currentSts, err := r.client.GetStatefulSet(stsName, r.instance.Namespace)
		if err != nil {
			return false, "", err
		}
		if currentSts.Status.AvailableReplicas != *currentSts.Spec.Replicas {
			lg.Info(fmt.Sprintf("Waiting for statefulset to become ready: %s", stsName))
			return false, nodePool.Component, nil
		}
	}
	return true, "", nil
}

// recordRemovedPoolHolds writes the waitingForNodePool hold for every pool that
// was dropped from the spec and is still being removed. cleanupStatefulSets
// does not run while a spec pool is unready, so this is where that wait is
// recorded.
func (r *ScalerReconciler) recordRemovedPoolHolds(unreadyPool string) error {
	if unreadyPool == "" {
		return nil
	}
	removed, err := r.removedNodePools()
	if err != nil {
		return err
	}
	for i := range removed {
		componentStatus := opensearchv1.ComponentStatus{
			Component:   "Scaler",
			Status:      "Waiting",
			Description: removed[i].nodePool.Component,
		}
		currentStatus, found := helpers.FindFirstPartial(r.instance.Status.ComponentsStatus, componentStatus, helpers.GetByDescriptionAndComponent)
		if ptr.Deref(removed[i].sts.Spec.Replicas, 1) == 0 && !found {
			continue
		}
		if !found {
			currentStatus = componentStatus
		}
		if err := r.recordHold(currentStatus, removed[i].nodePool.Component, unreadyPool); err != nil {
			return err
		}
	}
	return nil
}

// scalerBlocksEmptyDirRecovery reports whether a Scaler status means scaling
// has started. Blocked and a hold with no node excluded leave the cluster
// unchanged, so emptyDir recovery can run.
func scalerBlocksEmptyDirRecovery(status opensearchv1.ComponentStatus) bool {
	if status.Status == "Blocked" {
		return false
	}
	if conditionWithPrefix(status.Conditions, holdConditionPrefix) != "" &&
		status.Status != "Excluded" && status.Status != "Drained" {
		return false
	}
	return true
}

// removedNodePool is the StatefulSet of a node pool that is no longer in the spec,
// with a node pool rebuilt from it that asks for zero replicas.
type removedNodePool struct {
	nodePool opensearchv1.NodePool
	sts      appsv1.StatefulSet
}

func (r *ScalerReconciler) removedNodePools() ([]removedNodePool, error) {
	stsList, err := r.client.ListStatefulSets(client.InNamespace(r.instance.Namespace),
		client.MatchingLabels{helpers.ClusterLabel: r.instance.Name})
	if err != nil {
		return nil, err
	}
	var removed []removedNodePool
	for _, sts := range stsList.Items {
		if builders.STSInNodePools(sts, r.instance.Spec.NodePools) {
			continue
		}
		component := sts.Labels[helpers.NodePoolLabel]
		if component == "" {
			component = strings.TrimPrefix(sts.Name, r.instance.Name+"-")
		}
		removed = append(removed, removedNodePool{
			nodePool: opensearchv1.NodePool{Component: component, Replicas: 0, Roles: statefulSetRoles(sts)},
			sts:      sts,
		})
	}
	return removed, nil
}

// statefulSetRoles reads the roles a node pool StatefulSet was built with from the
// node.roles env of its OpenSearch container, the last value winning as for the
// kubelet. Without one the pool is handled as a data pool, so its shards are
// drained before a node goes.
func statefulSetRoles(sts appsv1.StatefulSet) []string {
	var roles []string
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name != "opensearch" {
			continue
		}
		for _, env := range container.Env {
			if env.Name != "node.roles" {
				continue
			}
			roles = nil
			for _, role := range strings.Split(env.Value, ",") {
				if role = strings.TrimSpace(role); role != "" {
					roles = append(roles, role)
				}
			}
		}
	}
	if len(roles) == 0 {
		roles = []string{"data"}
	}
	pool := opensearchv1.NodePool{Roles: roles}
	if helpers.IsMasterStatefulSet(sts) && !helpers.HasManagerRole(&pool) {
		roles = append(roles, "cluster_manager")
	}
	return roles
}

func (r *ScalerReconciler) cleanupStatefulSets(result *reconciler.CombinedResult) {
	removed, err := r.removedNodePools()
	if err != nil {
		result.Combine(&ctrl.Result{}, err)
		return
	}
	for i := range removed {
		result.Combine(r.removeNodePool(&removed[i]))
	}
}

// removeNodePool takes a node pool that was dropped from the spec down to zero,
// one node at a time, through the same steps, checks, hold and status entry as a
// replica change. Its StatefulSet is deleted once no node and no scale-down
// status is left.
func (r *ScalerReconciler) removeNodePool(removed *removedNodePool) (*ctrl.Result, error) {
	componentStatus := opensearchv1.ComponentStatus{Component: "Scaler", Description: removed.nodePool.Component}
	_, inProgress := helpers.FindFirstPartial(r.instance.Status.ComponentsStatus, componentStatus, helpers.GetByDescriptionAndComponent)
	if ptr.Deref(removed.sts.Spec.Replicas, 1) > 0 || inProgress {
		requeue, err := r.reconcileReplicas(&removed.nodePool, removed.sts)
		return scalerResult(requeue), err
	}

	lg := log.FromContext(r.ctx)
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	lg.Info(fmt.Sprintf("Removing statefulset: %s", removed.sts.Name))
	r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Scaler", "Deleting StatefulSet %s of removed node pool %s", removed.sts.Name, removed.nodePool.Component)
	return r.client.ReconcileResource(&removed.sts, reconciler.StateAbsent)
}

func (r *ScalerReconciler) recordDrainWait(currentStatus opensearchv1.ComponentStatus, clusterClient *services.OsClusterClient, stuckShard responses.CatShardsResponse, nodeName, nodePoolGroupName string, annotations map[string]string) error {
	lg := log.FromContext(r.ctx)
	startedAt, ok := drainStartedAt(currentStatus.Conditions)
	if !ok {
		startedAt = time.Now().UTC()
	}
	stalled := drainHasStalled(startedAt, time.Now().UTC(), drainStallWarningAfter)
	alreadyStalled := hasDrainStalledCondition(currentStatus.Conditions)
	reason := conditionWithPrefix(currentStatus.Conditions, reasonConditionPrefix)
	if stalled && !alreadyStalled {
		reason = r.explainStalledDrain(clusterClient, stuckShard, nodeName)
		if reason != "" {
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler",
				"Drain of node %s of node pool %s has made no progress for %s: %s",
				nodeName, nodePoolGroupName, drainStallWarningAfter, reason)
		} else {
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler",
				"Drain of node %s of node pool %s has made no progress for %s. Check remaining capacity, disk watermarks and replica settings",
				nodeName, nodePoolGroupName, drainStallWarningAfter)
		}
	}
	newConditions := scalerDrainConditions(nodeName, startedAt, stalled || alreadyStalled, reason)
	if drainConditionsEqual(currentStatus.Conditions, newConditions) {
		return nil
	}
	componentStatus := opensearchv1.ComponentStatus{
		Component:   "Scaler",
		Status:      "Excluded",
		Description: nodePoolGroupName,
		Conditions:  newConditions,
	}
	err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = helpers.Replace(currentStatus, componentStatus, instance.Status.ComponentsStatus)
	})
	if err != nil {
		lg.Error(err, "failed to update drain wait status")
		return err
	}
	return nil
}

// explainStalledDrain asks OpenSearch once, when a drain is first seen as
// stalled, why one of the shards left on the node is not moving. If the call
// fails, the stall is still reported, just without the explanation.
func (r *ScalerReconciler) explainStalledDrain(clusterClient *services.OsClusterClient, shard responses.CatShardsResponse, nodeName string) string {
	explanation, err := services.ExplainStuckShard(clusterClient, shard, nodeName)
	if err != nil {
		log.FromContext(r.ctx).Error(err, fmt.Sprintf("failed to explain why %s[%s] is not leaving %s", shard.Index, shard.Shard, nodeName))
		return ""
	}
	if len(explanation) > maxReasonLength {
		explanation = explanation[:maxReasonLength] + "..."
	}
	return explanation
}

func scalerTargetNodeName(conditions []string) string {
	if len(conditions) == 0 {
		return ""
	}
	return conditions[0]
}

func drainStartedAt(conditions []string) (time.Time, bool) {
	for _, condition := range conditions {
		if strings.HasPrefix(condition, drainStartedConditionPrefix) {
			startedAt, err := time.Parse(time.RFC3339, strings.TrimPrefix(condition, drainStartedConditionPrefix))
			if err == nil {
				return startedAt, true
			}
		}
	}
	return time.Time{}, false
}

func hasDrainStalledCondition(conditions []string) bool {
	for _, condition := range conditions {
		if condition == drainStalledCondition {
			return true
		}
	}
	return false
}

// scalerDrainConditions keeps the node name first: scalerTargetNodeName and the
// voting-exclusion bookkeeping read it from there.
func scalerDrainConditions(nodeName string, startedAt time.Time, stalled bool, reason string) []string {
	conditions := []string{nodeName}
	if !startedAt.IsZero() {
		conditions = append(conditions, drainStartedConditionPrefix+startedAt.UTC().Format(time.RFC3339))
	}
	if stalled {
		conditions = append(conditions, drainStalledCondition)
	}
	if reason != "" {
		conditions = append(conditions, reasonConditionPrefix+reason)
	}
	return conditions
}

// conditionWithPrefix returns the value of the first condition with prefix, or "".
func conditionWithPrefix(conditions []string, prefix string) string {
	for _, condition := range conditions {
		if value, found := strings.CutPrefix(condition, prefix); found {
			return value
		}
	}
	return ""
}

func withoutConditionPrefix(conditions []string, prefix string) []string {
	var kept []string
	for _, condition := range conditions {
		if !strings.HasPrefix(condition, prefix) {
			kept = append(kept, condition)
		}
	}
	return kept
}

func scaleRangeConditions(from, to int32) []string {
	return []string{scaleFromCondition + strconv.Itoa(int(from)), scaleToCondition + strconv.Itoa(int(to))}
}

// scaleRangeOf keeps the from/to conditions of a scale-up so they stay visible
// while its pods come up.
func scaleRangeOf(conditions []string) []string {
	var kept []string
	for _, condition := range conditions {
		if strings.HasPrefix(condition, scaleFromCondition) || strings.HasPrefix(condition, scaleToCondition) {
			kept = append(kept, condition)
		}
	}
	return kept
}

func drainHasStalled(startedAt, now time.Time, threshold time.Duration) bool {
	if startedAt.IsZero() || threshold <= 0 {
		return false
	}
	return !now.Before(startedAt.Add(threshold))
}

func drainConditionsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sweepVotingConfigExclusions clears voting-config exclusions that no in-flight
// master removal owns any more. Two cases are distinguished:
//
//   - every excluded node has left the cluster: the removal completed but its
//     clear was never issued or failed (the bootstrap pod, an operator restart).
//     Clear with wait_for_removal=true, which returns at once.
//   - every excluded node is a live member of a pool in the spec that nothing is
//     removing (a failure after the POST, a pool re-added mid-removal). Such a
//     node is silently out of the voting configuration and a later restart of any
//     other master can lose quorum. Clear with wait_for_removal=false so it votes
//     again, and record a Warning.
//
// Anything in between (some excluded node still leaving) is left alone: clearing
// without wait while a voter is terminating can put it back into the voting
// configuration right before it dies. Errors are logged, never returned, so a
// failed sweep cannot block the reconcile chain.
func (r *ScalerReconciler) sweepVotingConfigExclusions(clusterClient *services.OsClusterClient) {
	lg := log.FromContext(r.ctx)
	excluded, err := services.GetVotingConfigExclusions(clusterClient)
	if err != nil {
		lg.Error(err, "failed to read voting config exclusions")
		return
	}
	if len(excluded) == 0 {
		return
	}
	nodes, err := clusterClient.CatNodes()
	if err != nil {
		lg.Error(err, "failed to list cluster nodes for voting config exclusion sweep")
		return
	}
	members := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		members[n.Name] = true
	}

	var present, dangling []string
	for _, name := range excluded {
		if !members[name] {
			continue
		}
		present = append(present, name)
		isDangling, err := r.isDanglingVotingExclusion(name)
		if err != nil {
			lg.Error(err, "failed to inspect excluded node for voting config exclusion sweep", "node", name)
			return
		}
		if isDangling {
			dangling = append(dangling, name)
		}
	}

	if len(present) == 0 {
		lg.Info("Clearing voting config exclusions left by a completed master removal", "nodes", strings.Join(excluded, ","))
		if err := services.ClearVotingConfigExclusions(clusterClient, lg); err != nil {
			lg.Error(err, "failed to clear leftover voting config exclusions; will retry")
		}
		return
	}
	if len(dangling) != len(present) {
		// A removal is still in flight; its own path (or a later sweep) clears.
		return
	}
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Scaler",
		"Clearing stale voting config exclusion for live node(s) %s so they can vote again", strings.Join(dangling, ","))
	lg.Info("Clearing stale voting config exclusions on live master-eligible nodes", "nodes", strings.Join(dangling, ","))
	if err := clusterClient.ClearVotingConfigExclusions(r.ctx, false); err != nil {
		lg.Error(err, "failed to clear stale voting config exclusions; will retry")
	}
}

// isDanglingVotingExclusion reports whether an excluded node that is still a
// cluster member is one nothing is removing: its pod exists, is not
// terminating, belongs to a node pool in the spec within that pool's current
// replica count, and no Scaler status targets it. The bootstrap pod is owned by
// the cluster reconciler while it exists.
func (r *ScalerReconciler) isDanglingVotingExclusion(nodeName string) (bool, error) {
	if nodeName == builders.BootstrapPodName(r.instance) {
		return false, nil
	}
	for _, cs := range r.instance.Status.ComponentsStatus {
		if cs.Component == "Scaler" && (cs.Status == "Excluded" || cs.Status == "Drained") && scalerTargetNodeName(cs.Conditions) == nodeName {
			return false, nil
		}
	}
	pod, err := r.client.GetPod(nodeName, r.instance.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if pod.DeletionTimestamp != nil {
		return false, nil
	}
	for i := range r.instance.Spec.NodePools {
		nodePool := r.instance.Spec.NodePools[i]
		if !helpers.HasManagerRole(&nodePool) {
			continue
		}
		sts, err := r.client.GetStatefulSet(builders.StsName(r.instance, &nodePool), r.instance.Namespace)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		for ord := int32(0); ord < ptr.Deref(sts.Spec.Replicas, 1); ord++ {
			if helpers.ReplicaHostName(sts, ord) == nodeName {
				return true, nil
			}
		}
	}
	return false, nil
}
