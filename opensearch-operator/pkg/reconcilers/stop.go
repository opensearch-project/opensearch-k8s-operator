package reconcilers

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	stopReconcilerName = "stop"
	// stoppedPollInterval is how often a stopped cluster is checked again.
	stoppedPollInterval = 30 * time.Second
)

// StopReconciler implements spec.stopped. It only changes replicas and the PVC retention policy, and the
// images and command if the stop interrupted an upgrade. The replicas each StatefulSet had are kept in
// helpers.StoppedReplicasAnnotation, which is also what marks a StatefulSet as stopped. Everything else
// in the spec that changes in the meantime is left to the regular reconcilers after the start.
type StopReconciler struct {
	client   k8s.K8sClient
	ctx      context.Context
	recorder record.EventRecorder
	instance *opensearchv1.OpenSearchCluster

	// StoppedMessage describes the stopped cluster. It is empty if the pass did not leave it stopped.
	StoppedMessage string
	// WaitsFor is the work that has to finish before the cluster can be stopped, or empty.
	WaitsFor string
}

func NewStopReconciler(
	client client.Client,
	ctx context.Context,
	recorder record.EventRecorder,
	instance *opensearchv1.OpenSearchCluster,
) *StopReconciler {
	return &StopReconciler{
		client:   k8s.NewK8sClient(client, ctx, reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", stopReconcilerName))),
		ctx:      ctx,
		recorder: recorder,
		instance: instance,
	}
}

func (r *StopReconciler) Name() string { return stopReconcilerName }

// Stop scales everything to 0. While the cluster is stopped it ends the chain with a requeue, so no
// other reconciler acts on a cluster without pods.
func (r *StopReconciler) Stop() (ctrl.Result, error) {
	if !r.instance.Spec.Stopped {
		return ctrl.Result{}, nil
	}
	statefulSets, stopped, err := r.statefulSets()
	if err != nil {
		return ctrl.Result{}, err
	}
	// Once the first StatefulSet is scaled down there is no cluster left to wait for.
	if !stopped {
		if pool := emptyDirPool(r.instance, statefulSets); pool != "" {
			err := fmt.Errorf("cannot stop the cluster: node pool %s uses emptyDir, its data would be lost", pool)
			r.event("Warning", err.Error())
			return ctrl.Result{}, AsTerminal(err)
		}
		if r.WaitsFor, err = r.unfinishedWork(statefulSets); err != nil || r.WaitsFor != "" {
			return ctrl.Result{}, err
		}
		if len(statefulSets) > 0 {
			r.event("Normal", "Stopping the cluster")
		}
	}

	specPolicy := ptr.Deref(r.instance.Spec.General.PersistentVolumeClaimRetentionPolicy, appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{})
	for i := range statefulSets {
		sts := &statefulSets[i]
		if sts.Annotations[helpers.StoppedReplicasAnnotation] == "" {
			if sts.Annotations == nil {
				sts.Annotations = map[string]string{}
			}
			sts.Annotations[helpers.StoppedReplicasAnnotation] = strconv.Itoa(int(ptr.Deref(sts.Spec.Replicas, 1)))
		}
		if policy := sts.Spec.PersistentVolumeClaimRetentionPolicy; policy != nil {
			// Must change together with the replicas: whenScaled: Delete would delete every data PVC.
			policy.WhenScaled = appsv1.RetainPersistentVolumeClaimRetentionPolicyType
			// Kubernetes only applies whenDeleted to PVCs that have a pod, after this it is too late.
			policy.WhenDeleted = cmp.Or(specPolicy.WhenDeleted, appsv1.RetainPersistentVolumeClaimRetentionPolicyType)
		}
		sts.Spec.Replicas = ptr.To(int32(0))
		if _, err := r.client.ReconcileResource(sts, reconciler.StatePresent); err != nil {
			return ctrl.Result{}, err
		}
	}

	dashboards, err := helpers.GetDashboardsDeployment(r.client, r.instance.Name, r.instance.Namespace)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	if err == nil && metav1.IsControlledBy(dashboards, r.instance) {
		// The dashboards reconciler sets the replicas from the spec again after the start.
		dashboards.Spec.Replicas = ptr.To(int32(0))
		if _, err := r.client.ReconcileResource(dashboards, reconciler.StatePresent); err != nil {
			return ctrl.Result{}, err
		}
	}

	r.StoppedMessage = "the cluster is stopped"
	return ctrl.Result{Requeue: true, RequeueAfter: stoppedPollInterval}, nil
}

// Start brings all node pools of a stopped cluster back at once. The scaler would add one node per
// pool and pass, and no quorum can form until a majority of the cluster managers is back.
func (r *StopReconciler) Start() (ctrl.Result, error) {
	if r.instance.Spec.Stopped {
		return ctrl.Result{}, nil
	}
	statefulSets, stopped, err := r.statefulSets()
	if err != nil {
		return ctrl.Result{}, err
	}
	if !stopped {
		for i := range statefulSets {
			sts := &statefulSets[i]
			// The pods must exist before another reconciler changes their template. Otherwise a new
			// version or storage reaches all nodes at once instead of one after the other.
			if _, started := sts.Annotations[helpers.StoppedReplicasAnnotation]; started && sts.Status.ObservedGeneration < sts.Generation {
				return ctrl.Result{Requeue: true, RequeueAfter: time.Second}, nil
			}
		}
		return ctrl.Result{}, nil
	}

	pools := map[string]opensearchv1.NodePool{}
	for _, pool := range r.instance.Spec.NodePools {
		pools[builders.StsName(r.instance, &pool)] = pool
	}
	// A node that does not come back takes its vote and its shards with it, and draining it needs a
	// running cluster. Check every StatefulSet before starting the first one.
	for i := range statefulSets {
		sts := &statefulSets[i]
		stoppedReplicas := sts.Annotations[helpers.StoppedReplicasAnnotation]
		if stoppedReplicas == "" {
			continue
		}
		previous, err := strconv.ParseInt(stoppedReplicas, 10, 32)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("StatefulSet %s: invalid annotation %s: %w", sts.Name, helpers.StoppedReplicasAnnotation, err)
		}
		if replicas := pools[sts.Name].Replicas; int64(replicas) < previous {
			r.StoppedMessage = fmt.Sprintf(
				"cannot start the cluster: node pool %s had %d replicas when it was stopped and has %d in the spec; restore them, and scale down once the cluster is running",
				sts.Labels[helpers.NodePoolLabel], previous, replicas)
			r.event("Warning", r.StoppedMessage)
			return ctrl.Result{Requeue: true, RequeueAfter: stoppedPollInterval}, nil
		}
		// A pod that is still shutting down is created again from the template the StatefulSet has by then.
		// The timestamp is the end of its grace period. Much later than that only a pod on a dead node is
		// left, which must not block the start.
		for ordinal := range previous {
			pod, err := r.client.GetPod(fmt.Sprintf("%s-%d", sts.Name, ordinal), sts.Namespace)
			if client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			if pod.DeletionTimestamp != nil && time.Since(pod.DeletionTimestamp.Time) < stoppedPollInterval {
				r.StoppedMessage = "the cluster starts once its pods have shut down"
				return ctrl.Result{Requeue: true, RequeueAfter: time.Second}, nil
			}
		}
	}

	r.event("Normal", "Starting the cluster")
	for i := range statefulSets {
		sts := &statefulSets[i]
		if sts.Annotations[helpers.StoppedReplicasAnnotation] == "" {
			continue
		}
		pool := pools[sts.Name]
		sts.Spec.Replicas = &pool.Replicas
		upgrade, _ := helpers.FindFirstPartial(r.instance.Status.ComponentsStatus,
			opensearchv1.ComponentStatus{Component: componentNameUpgrader, Description: pool.Component}, helpers.GetByDescriptionAndComponent)
		if r.upgradeStarted(sts) && upgrade.Status != "Upgraded" {
			// The stop interrupted an upgrade, so the template has the new version. If the spec has an older one
			// by now, no node may open its data with the new version, because it could not go back. The command
			// goes with the image: it installs the plugins, and a plugin only works with one version.
			template := &sts.Spec.Template.Spec
			container := &template.Containers[0]
			spec := builders.NewSTSForNodePool("", r.instance, pool, "", nil, nil).Spec.Template.Spec.Containers[0]
			for i := range template.InitContainers { // the keystore and the node attributes use the same image
				if template.InitContainers[i].Image == container.Image {
					template.InitContainers[i].Image = spec.Image
				}
			}
			container.Image, container.Command = spec.Image, spec.Command
		}
		// ReconcileResource merges in the existing annotations, so a deleted key would come back.
		sts.Annotations[helpers.StoppedReplicasAnnotation] = ""
		if _, err := r.client.ReconcileResource(sts, reconciler.StatePresent); err != nil {
			return ctrl.Result{}, err
		}
	}
	// End the pass here: the cluster reconciler copies the replicas from the cached StatefulSet,
	// which may still say 0.
	return ctrl.Result{Requeue: true, RequeueAfter: time.Second}, nil
}

// statefulSets returns the StatefulSets of the cluster and whether any of them is marked as stopped.
// They are sorted because the cache lists them in random order: a status message that names a
// different node pool in every pass would trigger the next pass each time.
func (r *StopReconciler) statefulSets() ([]appsv1.StatefulSet, bool, error) {
	list, err := r.client.ListStatefulSets(client.InNamespace(r.instance.Namespace),
		client.MatchingLabels{helpers.ClusterLabel: r.instance.Name})
	if err != nil {
		return nil, false, err
	}
	slices.SortFunc(list.Items, func(a, b appsv1.StatefulSet) int { return cmp.Compare(a.Name, b.Name) })
	stopped := slices.ContainsFunc(list.Items, func(sts appsv1.StatefulSet) bool {
		return sts.Annotations[helpers.StoppedReplicasAnnotation] != ""
	})
	return list.Items, stopped, nil
}

// unfinishedWork returns what has to finish before the cluster can be stopped, or "". A drain and the
// removal of the bootstrap pod leave voting exclusions behind. An upgrade and a rolling restart would
// reach all remaining nodes at once with the next start, even if the first one did not come up.
func (r *StopReconciler) unfinishedWork(statefulSets []appsv1.StatefulSet) (string, error) {
	status := r.instance.Status
	if !status.Initialized {
		return "bootstrap", nil
	}
	// Work that needs OpenSearch cannot finish without a node that is ready, and goes on after the start.
	// The health does not tell: it is also unknown while a securityconfig update changes the admin
	// password, and after a stop in the middle of that the nodes would not get ready again.
	nodeReady := slices.ContainsFunc(statefulSets, func(sts appsv1.StatefulSet) bool {
		// The status is empty for a moment after a StatefulSet was deleted and created again.
		return sts.Status.ReadyReplicas > 0 || sts.Status.ObservedGeneration < sts.Generation
	})
	if nodeReady {
		if message, ok := upgradeInFlight(status); ok {
			return message, nil
		}
		// Once the security plugin is disabled, nothing updates this status any more.
		if cs, ok := findComponent(status, securityConfigComponentName); ok && cs.Status == securityConfigStatusRunning &&
			helpers.IsSecurityPluginEnabled(r.instance) {
			return "securityconfig update", nil
		}
		if cs, ok := findComponent(status, componentName); ok && cs.Status == statusInProgress {
			return "rolling restart", nil
		}
	}

	for i := range r.instance.Spec.NodePools {
		if work, err := r.unfinishedPool(&r.instance.Spec.NodePools[i], statefulSets, nodeReady); err != nil || work != "" {
			return work, err
		}
	}
	for i := range statefulSets {
		if !builders.STSInNodePools(statefulSets[i], r.instance.Spec.NodePools) {
			return "removal of node pool " + statefulSets[i].Labels[helpers.NodePoolLabel], nil
		}
	}

	_, err := r.client.GetPod(builders.BootstrapPodName(r.instance), r.instance.Namespace)
	if err == nil {
		return "removal of the bootstrap pod", nil
	}
	return "", client.IgnoreNotFound(err)
}

// unfinishedPool does the part of unfinishedWork that concerns a single node pool.
func (r *StopReconciler) unfinishedPool(pool *opensearchv1.NodePool, statefulSets []appsv1.StatefulSet, nodeReady bool) (string, error) {
	name := builders.StsName(r.instance, pool)
	var sts *appsv1.StatefulSet
	for i := range statefulSets {
		if statefulSets[i].Name == name && statefulSets[i].DeletionTimestamp == nil {
			sts = &statefulSets[i]
		}
	}
	scaler, _ := helpers.FindFirstPartial(r.instance.Status.ComponentsStatus,
		opensearchv1.ComponentStatus{Component: "Scaler", Description: pool.Component}, helpers.GetByDescriptionAndComponent)
	draining := nodeReady && (scaler.Status == "Excluded" || scaler.Status == "Drained")
	// With whenScaled: Delete the PVC of a removed node is only deleted together with its pod.
	if draining || (sts != nil && max(ptr.Deref(sts.Spec.Replicas, 1), sts.Status.Replicas) > pool.Replicas) {
		return "scale-down of node pool " + pool.Component, nil
	}
	outdated := sts != nil && (sts.Status.UpdatedReplicas < sts.Status.Replicas || sts.Status.ObservedGeneration < sts.Generation)
	if nodeReady && outdated && r.upgradeStarted(sts) {
		return "upgrade of node pool " + pool.Component, nil
	}

	// By name, because pods created by operator 2.x do not have the current labels yet.
	for ordinal := range pool.Replicas {
		pod, err := r.client.GetPod(fmt.Sprintf("%s-%d", name, ordinal), r.instance.Namespace)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		// Some changes delete the StatefulSet and create it again while its pods keep running.
		if sts == nil && pod.DeletionTimestamp == nil {
			return "recreation of the StatefulSet of node pool " + pool.Component, nil
		}
		// After a storage change the data stays on the old volume until the pod is replaced.
		if sts != nil && !equality.Semantic.DeepEqual(localDataVolume(pod.Spec.Volumes), localDataVolume(sts.Spec.Template.Spec.Volumes)) {
			return "storage change of node pool " + pool.Component, nil
		}
	}
	return "", nil
}

// upgradeStarted returns whether the pod template already has another version than the cluster runs. The
// Upgrader status does not tell: it is written after the templates, and not at all while an error in
// another part of the spec ends the pass in between. The spec may have changed since. So this goes by the
// name of the default image, <repository>/opensearch:<version>. Custom images with that name often have a
// suffix after the version, and some admission webhooks add a digest. If a custom image with that name has
// an unrelated tag and is changed while the cluster is stopped, all nodes start with the new image at once.
func (r *StopReconciler) upgradeStarted(sts *appsv1.StatefulSet) bool {
	version, isDefault := strings.CutPrefix(path.Base(sts.Spec.Template.Spec.Containers[0].Image), "opensearch:")
	version, _, _ = strings.Cut(version, "@")
	return isDefault && !strings.HasPrefix(version+"-", r.instance.Status.Version+"-")
}

func (r *StopReconciler) event(eventType, message string) {
	r.recorder.AnnotatedEventf(r.instance, map[string]string{"cluster-name": r.instance.GetName()}, eventType, "Stop", "%s", message)
}

// emptyDirPool returns a node pool that keeps its data in an emptyDir, or "". The StatefulSets are
// checked as well because the spec may just have been changed to another storage.
func emptyDirPool(instance *opensearchv1.OpenSearchCluster, statefulSets []appsv1.StatefulSet) string {
	if pool := helpers.EmptyDirNodePool(instance); pool != "" {
		return pool
	}
	for i := range statefulSets {
		if volume := localDataVolume(statefulSets[i].Spec.Template.Spec.Volumes); volume != nil && volume.EmptyDir != nil {
			return statefulSets[i].Labels[helpers.NodePoolLabel]
		}
	}
	return ""
}

// localDataVolume returns the emptyDir or hostPath volume of a node, or nil if its data is on a PVC.
func localDataVolume(volumes []corev1.Volume) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == "data" && volumes[i].PersistentVolumeClaim == nil {
			return &volumes[i]
		}
	}
	return nil
}
