package reconcilers

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const stopReconcilerName = "stop"

// StopReconciler decides when spec.stopped takes effect and when a start has finished. It
// records both, and a stop that waits, in the Stop component status; the cluster and Dashboards
// reconcilers do the scaling, see helpers.IsClusterStopped and helpers.IsClusterStarting.
type StopReconciler struct {
	client   k8s.K8sClient
	recorder record.EventRecorder
	instance *opensearchv1.OpenSearchCluster
	logger   logr.Logger
}

func NewStopReconciler(
	client client.Client,
	ctx context.Context,
	recorder record.EventRecorder,
	instance *opensearchv1.OpenSearchCluster,
) *StopReconciler {
	return &StopReconciler{
		client:   k8s.NewK8sClient(client, ctx, reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", stopReconcilerName))),
		recorder: recorder,
		instance: instance,
		logger:   log.FromContext(ctx).WithValues("reconciler", stopReconcilerName),
	}
}

func (r *StopReconciler) Name() string { return stopReconcilerName }

func (r *StopReconciler) Reconcile() (ctrl.Result, error) {
	switch {
	case helpers.IsClusterStarting(r.instance):
		return r.finishStart()
	case !r.instance.Spec.Stopped && helpers.IsStopInEffect(r.instance):
		// The cluster stays stopped until the spec is fixed.
		return ctrl.Result{}, AsTerminal(fmt.Errorf("cannot start the cluster: %s", helpers.StartBlocker(r.instance)))
	case r.instance.Spec.Stopped && !helpers.IsStopInEffect(r.instance):
		return r.stop()
	case !r.instance.Spec.Stopped:
		// spec.stopped was cleared while the stop was waiting.
		if _, waiting := r.waitingFor(); waiting {
			return ctrl.Result{}, r.setStopStatus(nil)
		}
	}
	return ctrl.Result{}, nil
}

// waitingFor returns what a stop that has not taken effect yet waits for.
func (r *StopReconciler) waitingFor() (string, bool) {
	entry, found := findComponent(r.instance.Status, helpers.StopComponent)
	return entry.Description, found && entry.Status == helpers.StopStatusWaiting
}

// setStopStatus replaces the Stop entry with entry, or removes it when entry is nil.
func (r *StopReconciler) setStopStatus(entry *opensearchv1.ComponentStatus) error {
	return r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = removeComponentStatusesByComponent(instance.Status.ComponentsStatus, helpers.StopComponent)
		if entry != nil {
			instance.Status.ComponentsStatus = append(instance.Status.ComponentsStatus, *entry)
		}
	})
}

func (r *StopReconciler) stop() (ctrl.Result, error) {
	// Checked here as well as in the webhook, which can be disabled.
	for _, nodePool := range r.instance.Spec.NodePools {
		if nodePool.Persistence != nil && nodePool.Persistence.EmptyDir != nil {
			return ctrl.Result{}, AsTerminal(fmt.Errorf("cannot stop the cluster: node pool '%s' uses emptyDir, which loses its data when its pods are removed", nodePool.Component))
		}
	}
	blocker, err := r.stopBlocker()
	if err != nil {
		return ctrl.Result{}, err
	}
	if blocker != "" {
		// The rest of the chain runs so the work can finish.
		r.logger.Info("Waiting before stopping the cluster", "reason", blocker)
		// Recorded once per blocker: the event recorder drops a cluster's events once it has
		// sent too many in a short time.
		if previous, waiting := r.waitingFor(); waiting && previous == blocker {
			return ctrl.Result{}, nil
		}
		if err := r.setStopStatus(&opensearchv1.ComponentStatus{Component: helpers.StopComponent, Status: helpers.StopStatusWaiting, Description: blocker}); err != nil {
			return ctrl.Result{}, err
		}
		r.recorder.AnnotatedEventf(r.instance, map[string]string{"cluster-name": r.instance.Name}, "Normal", "Stop", "Waiting before stopping the cluster: %s", blocker)
		return ctrl.Result{}, nil
	}

	// The replicas and data volumes let the start refuse a node pool that was removed, shrunk or
	// moved to another data volume while stopped. stopBlocker has checked that the StatefulSets
	// and pods match them. The webhook allows any change until the stop has taken effect, so a
	// spec that changed since this pass read it is decided on again in the next pass.
	recorded := false
	entry := opensearchv1.ComponentStatus{Component: helpers.StopComponent, Status: helpers.StopStatusStopped, Conditions: helpers.StopConditions(r.instance)}
	err = r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		recorded = instance.Generation == r.instance.Generation
		if recorded {
			instance.Status.ComponentsStatus = append(removeComponentStatusesByComponent(instance.Status.ComponentsStatus, helpers.StopComponent), entry)
		}
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if !recorded {
		return ctrl.Result{Requeue: true}, nil
	}
	r.logger.Info("Stopping the cluster")
	r.recorder.AnnotatedEventf(r.instance, map[string]string{"cluster-name": r.instance.Name}, "Normal", "Stop", "Stopping the cluster")
	// End the pass so the scaler, upgrade and restart reconcilers don't start anything new.
	// The next pass scales the node pools to zero.
	return ctrl.Result{Requeue: true}, nil
}

// stopBlocker returns the work that has to finish before the cluster is stopped, or "" if there
// is none. A drain leaves voting exclusions in place until it completes, which would still be
// there when the cluster starts again, and an upgrade, a replica change or a securityconfig job
// would be cut off halfway. A removed node pool or the bootstrap pod would keep running, as
// nothing removes them while stopped. A rolling restart doesn't block: its allocation settings
// are transient, so the full restart clears them. The stop does wait while a pod that the
// rolling restart hasn't replaced yet is still on the node pool's old data volume.
func (r *StopReconciler) stopBlocker() (string, error) {
	status := r.instance.Status
	if !status.Initialized {
		return "the cluster has not bootstrapped yet", nil
	}
	if message, ok := upgradeInFlight(status); ok {
		return message, nil
	}
	if status.Version != "" && status.Version != r.instance.Spec.General.Version {
		return fmt.Sprintf("upgrading to %s", r.instance.Spec.General.Version), nil
	}
	// The securityconfig reconciler doesn't requeue in the pass that creates the job. A failed
	// job doesn't block, as it may keep failing; it is retried after the start.
	if cs, ok := findComponent(status, securityConfigComponentName); ok && cs.Status == securityConfigStatusRunning {
		return "applying the securityconfig", nil
	}
	// A Scaler entry that is only waiting for new pods to become ready holds no exclusions.
	for _, cs := range status.ComponentsStatus {
		if cs.Component == "Scaler" && (cs.Status == "Excluded" || cs.Status == "Drained") {
			return "scaling: " + describeComponent(cs), nil
		}
	}
	for i := range r.instance.Spec.NodePools {
		nodePool := &r.instance.Spec.NodePools[i]
		sts, err := r.client.GetStatefulSet(builders.StsName(r.instance, nodePool), r.instance.Namespace)
		// The cluster reconciler can recreate a StatefulSet earlier in the same pass, for example
		// to resize its volumes.
		if k8serrors.IsNotFound(err) {
			return fmt.Sprintf("waiting for StatefulSet %s", builders.StsName(r.instance, nodePool)), nil
		}
		if err != nil {
			return "", err
		}
		if replicas := ptr.Deref(sts.Spec.Replicas, 1); replicas != nodePool.Replicas {
			return fmt.Sprintf("scaling: node pool %s: %d of %d replicas", nodePool.Component, replicas, nodePool.Replicas), nil
		}
		// After a persistence change, a pod keeps its old data volume until the rolling restart
		// replaces it, and the start would bring it back on the new one. This compares with the
		// spec, as the StatefulSet read above can predate a recreate earlier in this pass.
		pods, err := helpers.ListPodsForNodePool(r.client, r.instance, nodePool)
		if err != nil {
			return "", err
		}
		for _, pod := range pods {
			if helpers.PodDataVolume(pod) != helpers.NodePoolDataVolume(nodePool) {
				return fmt.Sprintf("moving node pool %s to its new data volume", nodePool.Component), nil
			}
		}
	}
	// The scaler drains and deletes the StatefulSets of removed node pools without a status entry.
	stsList, err := r.client.ListStatefulSets(client.InNamespace(r.instance.Namespace), client.MatchingLabels{helpers.ClusterLabel: r.instance.Name})
	if err != nil {
		return "", err
	}
	for _, sts := range stsList.Items {
		if !builders.STSInNodePools(sts, r.instance.Spec.NodePools) {
			return fmt.Sprintf("removing StatefulSet %s of a removed node pool", sts.Name), nil
		}
	}
	if _, err := r.client.GetPod(builders.BootstrapPodName(r.instance), r.instance.Namespace); err == nil {
		return "removing the bootstrap pod", nil
	} else if !k8serrors.IsNotFound(err) {
		return "", err
	}
	return "", nil
}

// finishStart clears the Stop status once the cluster reconciler has put every node pool back
// at its spec replicas, which hands the replicas back to the scaler.
func (r *StopReconciler) finishStart() (ctrl.Result, error) {
	for i := range r.instance.Spec.NodePools {
		nodePool := &r.instance.Spec.NodePools[i]
		sts, err := r.client.GetStatefulSet(builders.StsName(r.instance, nodePool), r.instance.Namespace)
		// Not Requeue: true, which retries with an exponential backoff.
		if k8serrors.IsNotFound(err) || (err == nil && ptr.Deref(sts.Spec.Replicas, 1) != nodePool.Replicas) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.setStopStatus(nil); err != nil {
		return ctrl.Result{}, err
	}
	r.logger.Info("Starting the cluster")
	r.recorder.AnnotatedEventf(r.instance, map[string]string{"cluster-name": r.instance.Name}, "Normal", "Start", "Starting the cluster")
	return ctrl.Result{}, nil
}
