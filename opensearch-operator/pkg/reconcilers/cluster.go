package reconcilers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/patch"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/util"
	policyv1 "k8s.io/api/policy/v1"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/services"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const clusterReconcilerName = "cluster"

type ClusterReconciler struct {
	client                           k8s.K8sClient
	ctx                              context.Context
	recorder                         record.EventRecorder
	reconcilerContext                *ReconcilerContext
	instance                         *opensearchv1.OpenSearchCluster
	logger                           logr.Logger
	nodeAttributesClusterRoleName    string
	skipClusterRoleBindingManagement bool
	osClientTransport                http.RoundTripper
}

func NewClusterReconciler(
	client client.Client,
	ctx context.Context,
	recorder record.EventRecorder,
	reconcilerContext *ReconcilerContext,
	instance *opensearchv1.OpenSearchCluster,
	opts ...reconciler.ResourceReconcilerOption,
) *ClusterReconciler {
	return &ClusterReconciler{
		client: k8s.NewK8sClient(client, ctx, append(
			opts,
			reconciler.WithPatchCalculateOptions(patch.IgnoreVolumeClaimTemplateTypeMetaAndStatus(), patch.IgnoreStatusFields()),
			reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", clusterReconcilerName)),
		)...),
		ctx:                           ctx,
		recorder:                      recorder,
		reconcilerContext:             reconcilerContext,
		instance:                      instance,
		logger:                        log.FromContext(ctx),
		nodeAttributesClusterRoleName: builders.NodeAttributesClusterRoleName,
	}
}

func (r *ClusterReconciler) Name() string { return clusterReconcilerName }

// DisableClusterRoleBindingManagement prevents this reconciler from creating or
// deleting cluster-scoped RBAC. It is used by namespace-scoped installs that
// intentionally run without ClusterRoleBinding permissions.
func (r *ClusterReconciler) DisableClusterRoleBindingManagement() {
	r.skipClusterRoleBindingManagement = true
}

func (r *ClusterReconciler) SetNodeAttributesClusterRoleName(name string) {
	if name != "" {
		r.nodeAttributesClusterRoleName = name
	}
}

// SetOSClientTransport overrides the OpenSearch HTTP transport. Tests use this
// so voting-config calls in cleanupLegacyBootstrapResources hit httpmock instead of the network.
func (r *ClusterReconciler) SetOSClientTransport(transport http.RoundTripper) {
	r.osClientTransport = transport
}

func (r *ClusterReconciler) getNodeAttributesClusterRoleName() string {
	if r.nodeAttributesClusterRoleName == "" {
		return builders.NodeAttributesClusterRoleName
	}
	return r.nodeAttributesClusterRoleName
}

func (r *ClusterReconciler) canManageClusterRoleBindings() bool {
	return !r.skipClusterRoleBindingManagement
}

// reconcileServiceMonitor creates or removes the prometheus-operator
// ServiceMonitor. A missing ServiceMonitor CRD is tolerated in both
// directions so that it never blocks the rest of the reconcile chain
// (e.g. the dashboards deployment, see #746).
func (r *ClusterReconciler) reconcileServiceMonitor(result *reconciler.CombinedResult) {
	serviceMonitor := builders.NewServiceMonitor(r.instance)
	if r.instance.Spec.General.Monitoring.Enable {
		result.CombineErr(ctrl.SetControllerReference(r.instance, serviceMonitor, r.client.Scheme()))
		res, err := r.client.ReconcileResource(serviceMonitor, reconciler.StatePresent)
		if err != nil && isServiceMonitorCRDMissing(err) {
			r.logger.Info("ServiceMonitor CRD not found, skipping ServiceMonitor creation. Install the prometheus-operator CRDs to enable monitoring")
			if r.recorder != nil {
				r.recorder.Event(r.instance, "Warning", "Monitoring", "ServiceMonitor CRD not installed, skipping ServiceMonitor creation")
			}
			return
		}
		result.Combine(res, err)
	} else {
		res, err := r.client.ReconcileResource(serviceMonitor, reconciler.StateAbsent)
		if err != nil && isServiceMonitorCRDMissing(err) {
			r.logger.Info("ServiceMonitor crd not found, skipping deletion")
			return
		}
		result.Combine(res, err)
	}
}

// reconcileNetworkPolicy creates or removes the ingress-only NetworkPolicy.
// The feature is opt-in; when disabled only a policy controlled by this cluster is deleted.
func (r *ClusterReconciler) reconcileNetworkPolicy(result *reconciler.CombinedResult) {
	networkPolicy := builders.NewNetworkPolicyForCR(r.instance)
	if r.instance.Spec.General.NetworkPolicy.Enable {
		result.CombineErr(ctrl.SetControllerReference(r.instance, networkPolicy, r.client.Scheme()))
		result.Combine(r.client.ReconcileResource(networkPolicy, reconciler.StatePresent))
		return
	}
	result.CombineErr(r.client.DeleteNetworkPolicyIfControlledBy(networkPolicy.Name, networkPolicy.Namespace, r.instance))
}

// isServiceMonitorCRDMissing reports whether err indicates that the
// prometheus-operator ServiceMonitor CRD is not installed in the cluster.
func isServiceMonitorCRDMissing(err error) bool {
	if err == nil {
		return false
	}
	var noMatch *apimeta.NoKindMatchError
	if errors.As(err, &noMatch) {
		return true
	}
	return strings.Contains(err.Error(), "no matches for kind \"ServiceMonitor\"") ||
		strings.Contains(err.Error(), "unable to retrieve the complete list of server APIs: monitoring.coreos.com/v1")
}

func (r *ClusterReconciler) Reconcile() (ctrl.Result, error) {
	// lg := log.FromContext(r.ctx)
	result := reconciler.CombinedResult{}
	username, password, err := helpers.UsernameAndPassword(r.client, r.instance)
	if err != nil {
		return ctrl.Result{}, err
	}

	r.reconcileServiceMonitor(&result)
	r.reconcileNetworkPolicy(&result)
	clusterService := builders.NewServiceForCR(r.instance)
	result.CombineErr(ctrl.SetControllerReference(r.instance, clusterService, r.client.Scheme()))
	result.Combine(r.client.ReconcileResource(clusterService, reconciler.StatePresent))

	discoveryService := builders.NewDiscoveryServiceForCR(r.instance)
	result.CombineErr(ctrl.SetControllerReference(r.instance, discoveryService, r.client.Scheme()))
	result.Combine(r.client.ReconcileResource(discoveryService, reconciler.StatePresent))

	discoverRandomAdminSecret, err := helpers.DiscoverRandomAdminSecret(r.client, r.instance)
	if err == nil {
		result.CombineErr(ctrl.SetControllerReference(r.instance, discoverRandomAdminSecret, r.client.Scheme()))
		result.Combine(r.client.ReconcileResource(discoverRandomAdminSecret, reconciler.StatePresent))
	}

	discoverRandomContextSecret, err := helpers.DiscoverRandomContextSecret(r.client, r.instance)
	if err == nil {
		result.CombineErr(ctrl.SetControllerReference(r.instance, discoverRandomContextSecret, r.client.Scheme()))
		result.Combine(r.client.ReconcileResource(discoverRandomContextSecret, reconciler.StatePresent))
	}

	passwordSecret := builders.PasswordSecret(r.instance, username, password)
	result.CombineErr(ctrl.SetControllerReference(r.instance, passwordSecret, r.client.Scheme()))
	result.Combine(r.client.ReconcileResource(passwordSecret, reconciler.StatePresent))

	if !r.reconcileNodeAttributesRBAC(&result) {
		return result.Result, result.Err
	}

	// Best-effort cleanup of leftover bootstrap resources from older operator versions.
	result.Combine(r.cleanupLegacyBootstrapResources())

	if _, err := builders.InitialMasterNodes(r.instance); err != nil {
		r.logger.Error(err, "Invalid cluster spec")
		return ctrl.Result{}, err
	}

	cmResult, cmErr := r.reconcileInitialMasterNodesConfigMap()
	result.Combine(cmResult, cmErr)
	// Pods only read cluster.initial_master_nodes at start, and the key is optional.
	if cmErr != nil && !r.instance.Status.Initialized {
		return result.Result, result.Err
	}

	bootstrapPodExists, err := r.legacyBootstrapPodExists()
	if err != nil {
		return ctrl.Result{}, err
	}

	for _, nodePool := range r.instance.Spec.NodePools {
		headlessService := builders.NewHeadlessServiceForNodePool(r.instance, &nodePool)
		result.CombineErr(ctrl.SetControllerReference(r.instance, headlessService, r.client.Scheme()))
		result.Combine(r.client.ReconcileResource(headlessService, reconciler.StatePresent))

		result.Combine(r.reconcileNodeStatefulSet(nodePool, username, bootstrapPodExists))
	}

	// if Version isn't set we set it now to check for upgrades later.
	if r.instance.Status.Version == "" {
		err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
			instance.Status.Version = r.instance.Spec.General.Version
		})
		result.CombineErr(err)
	}

	// If the cluster is using only emptyDir, then check for failure and recreate if necessary
	if r.isEmptyDirCluster() {
		result.Combine(r.checkForEmptyDirRecovery())
	}

	return result.Result, result.Err
}

func (r *ClusterReconciler) reconcileNodeStatefulSet(nodePool opensearchv1.NodePool, username string, bootstrapPodExists bool) (*ctrl.Result, error) {
	found, nodePoolConfig := r.reconcilerContext.fetchNodePoolHash(nodePool.Component)

	// If config hasn't been set up for the node pool requeue
	if !found {
		return &ctrl.Result{
			Requeue: true,
		}, nil
	}

	// Use per-nodepool volumes if this nodepool has AdditionalConfig
	volumes := r.reconcilerContext.Volumes
	volumeMounts := r.reconcilerContext.VolumeMounts
	if len(nodePool.AdditionalConfig) > 0 {
		// Remove shared config volume and mount (if present) to override with nodepool-specific config
		filteredVolumes := make([]corev1.Volume, 0, len(volumes))
		for _, vol := range volumes {
			if vol.Name != "config" {
				filteredVolumes = append(filteredVolumes, vol)
			}
		}
		volumes = filteredVolumes

		filteredVolumeMounts := make([]corev1.VolumeMount, 0, len(volumeMounts))
		for _, mount := range volumeMounts {
			if mount.Name != "config" {
				filteredVolumeMounts = append(filteredVolumeMounts, mount)
			}
		}
		volumeMounts = filteredVolumeMounts

		// Add per-nodepool configmap volume (overrides shared config)
		volumes = append(volumes, corev1.Volume{
			Name: "config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: fmt.Sprintf("%s-%s-config", r.instance.Name, nodePool.Component),
					},
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "config",
			MountPath: r.instance.Spec.General.GetOpenSearchHome() + "/config/opensearch.yml",
			SubPath:   "opensearch.yml",
		})
	}

	sts := builders.NewSTSForNodePool(
		username,
		r.instance,
		nodePool,
		nodePoolConfig.ConfigHash,
		volumes,
		volumeMounts,
	)
	preExisting, getErr := r.client.GetStatefulSet(sts.Name, sts.Namespace)
	if getErr != nil && !k8serrors.IsNotFound(getErr) {
		return &ctrl.Result{}, getErr
	}
	var existingSTS *appsv1.StatefulSet
	if getErr == nil {
		existingSTS = &preExisting
	}
	builders.ApplyInitialMasterNodesEnv(sts, builders.ResolveInitialMasterNodesEnv(r.instance, existingSTS, bootstrapPodExists))
	if getErr == nil && !startupProbeCommandSet(nodePool) {
		builders.KeepLegacyStartupProbeHandler(sts, &preExisting, r.instance)
	}
	if err := ctrl.SetControllerReference(r.instance, sts, r.client.Scheme()); err != nil {
		return &ctrl.Result{}, err
	}

	// First ensure that the statefulset exists
	result, err := r.client.ReconcileResource(sts, reconciler.StateCreated)
	if err != nil || result != nil {
		return result, err
	}

	// Next get the existing statefulset. Reuse the pre-create read when the
	// object was already there; StateCreated does not update an existing one.
	var existing appsv1.StatefulSet
	if getErr == nil {
		existing = preExisting
	} else {
		existing, err = r.client.GetStatefulSet(sts.Name, sts.Namespace)
		if err != nil {
			return result, err
		}
	}

	// Fix selector.matchLabels (issue #311), need to recreate the STS for it as spec.selector is immutable
	if _, exists := existing.Spec.Selector.MatchLabels["opensearch.role"]; exists {
		r.logger.Info(fmt.Sprintf("Deleting statefulset %s while orphaning pods to fix labels", existing.Name))
		if err := helpers.WaitForSTSDelete(r.ctx, r.client, &existing); err != nil {
			r.logger.Error(err, "Failed to delete Statefulset for nodePool "+nodePool.Component)
			return result, err
		}
		result, err := r.client.ReconcileResource(sts, reconciler.StateCreated)
		if err != nil || result != nil {
			return result, err
		}
	}

	// Handle PodDisruptionBudget
	result, err = r.handlePDB(&nodePool)
	if err != nil {
		return result, err
	}

	// Handle PVC resizing

	// Default is PVC, or explicit check for PersistenceSource as PVC
	// Handle volume resizing, but only if we are using PVCs
	if nodePool.Persistence == nil || nodePool.Persistence.PVC != nil {
		err := r.maybeUpdateVolumes(&existing, nodePool)
		if err != nil {
			return result, err
		}
	}

	// Now set the desired replicas to be the existing replicas
	// This will allow the scaler reconciler to function correctly
	sts.Spec.Replicas = existing.Spec.Replicas

	// Don't update env vars on non data nodes while an upgrade is in progress
	// as we don't want uncontrolled restarts while we're doing an upgrade
	if r.instance.Status.Version != "" &&
		r.instance.Status.Version != r.instance.Spec.General.Version &&
		!helpers.HasDataRole(&nodePool) {
		sts.Spec.Template.Spec.Containers[0].Env = existing.Spec.Template.Spec.Containers[0].Env
	}

	// NOTE: This is needed for migration from opster.io/v1 to opensearch.org/v1. Update labels on orphaned pods to match the new StatefulSet's selector
	// to ensure they can be adopted by the new StatefulSet and counted correctly
	if err := r.updateOrphanedPodLabels(&existing, sts, &nodePool); err != nil {
		r.logger.Error(err, "Failed to update orphaned pod labels", "statefulset", sts.Name)
	}

	// Try to enforce the desired state - if it fails due to immutable field changes,
	// handle it with rolling pod deletion (similar to maybeUpdateVolumes pattern)
	result, err = r.client.ReconcileResource(sts, reconciler.StatePresent)
	if err != nil {
		// Check if this is an immutable field change error that requires recreation
		if r.isImmutableFieldChangeError(err) {
			return r.recreateSTSForImmutableFieldChange(&existing, sts)
		}
		// Return other errors as-is
		return result, err
	}
	return result, nil
}

func (r *ClusterReconciler) DeleteResources() (ctrl.Result, error) {
	result := reconciler.CombinedResult{}
	// Clean up the cluster-scoped ClusterRoleBinding created for node-attributes (it
	// has no owner reference and won't be garbage-collected automatically). The
	// shared ClusterRole is chart-managed and intentionally left in place.
	if r.canManageClusterRoleBindings() {
		result.CombineErr(r.client.DeleteClusterRoleBinding(builders.NodeAttributesClusterRoleBindingName(r.instance)))
	}
	return result.Result, result.Err
}

func (r *ClusterReconciler) reconcileNodeAttributesRBAC(result *reconciler.CombinedResult) bool {
	// When nodeAttributes are enabled and no custom serviceAccount is set, create a
	// dedicated ServiceAccount and a ClusterRoleBinding to the shared, chart-managed
	// node-attributes ClusterRole so the init container can read node labels. The
	// operator never creates the ClusterRole itself (it is shipped by the Helm chart
	// and explicitly allowed via the "bind" verb), which avoids granting broad node
	// read access or the "escalate" verb to the operator.
	if len(r.instance.Spec.General.NodeAttributes) > 0 && r.instance.Spec.General.ServiceAccount == "" {
		if !r.canManageClusterRoleBindings() {
			result.CombineErr(fmt.Errorf(
				"spec.general.nodeAttributes with a managed serviceAccount requires ClusterRoleBinding management; " +
					"set spec.general.serviceAccount to an account that can get nodes or install the operator with cluster-scoped RBAC",
			))
			return false
		}
		sa := builders.NodeAttributesManagedServiceAccount(r.instance)
		result.CombineErr(ctrl.SetControllerReference(r.instance, sa, r.client.Scheme()))
		result.Combine(r.client.ReconcileResource(sa, reconciler.StatePresent))

		result.CombineErr(r.client.EnsureClusterRoleBinding(
			builders.NodeAttributesClusterRoleBindingWithRoleName(r.instance, r.getNodeAttributesClusterRoleName()),
		))
		return true
	}

	// Ensure they are removed when nodeAttributes are disabled or a custom SA is in use.
	if r.canManageClusterRoleBindings() {
		result.CombineErr(r.client.DeleteClusterRoleBinding(builders.NodeAttributesClusterRoleBindingName(r.instance)))
	}
	sa := builders.NodeAttributesManagedServiceAccount(r.instance)
	result.Combine(r.client.ReconcileResource(sa, reconciler.StateAbsent))
	return true
}

// The ConfigMap only exists until the cluster is initialized, so a pod that restarts
// with an empty data dir can't bootstrap a new cluster.
func (r *ClusterReconciler) reconcileInitialMasterNodesConfigMap() (*ctrl.Result, error) {
	cm := builders.NewInitialMasterNodesConfigMap(r.instance)
	if r.instance.Status.Initialized {
		return r.client.ReconcileResource(cm, reconciler.StateAbsent)
	}
	if err := ctrl.SetControllerReference(r.instance, cm, r.client.Scheme()); err != nil {
		return &ctrl.Result{}, err
	}
	return r.client.ReconcileResource(cm, reconciler.StatePresent)
}

// legacyBootstrapPodExists reports whether an older operator's bootstrap pod is still present.
// A StatefulSet pod of the same name belongs to a node pool whose component is "bootstrap"
// and is not the legacy pod.
func (r *ClusterReconciler) legacyBootstrapPodExists() (bool, error) {
	pod, err := r.client.GetPod(builders.BootstrapPodName(r.instance), r.instance.Namespace)
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if isStatefulSetPod(&pod) {
		return false, nil
	}
	return true, nil
}

// startupProbeCommandSet reports whether the node pool spec overrides the startup probe command.
func startupProbeCommandSet(nodePool opensearchv1.NodePool) bool {
	return nodePool.Probes != nil && nodePool.Probes.Startup != nil && len(nodePool.Probes.Startup.Command) > 0
}

// isStatefulSetPod reports whether a StatefulSet controls the pod.
func isStatefulSetPod(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for _, ref := range pod.OwnerReferences {
		if ref.Controller != nil && *ref.Controller && ref.Kind == "StatefulSet" {
			return true
		}
	}
	return false
}

// cleanupLegacyBootstrapResources removes leftover bootstrap pods/PVCs left by older
// operator versions that used a dedicated bootstrap pod. Newer operators bootstrap via
// cluster-manager StatefulSet pods, so these resources are never recreated.
//
// Nothing is deleted until the cluster is initialized. A pod that is still a cluster
// member is excluded from the voting configuration and deleted only after the committed
// voting configuration lists some other node and not the bootstrap pod. Client failures
// return RequeueAfter without an error so the rest of the reconcile chain can still run.
func (r *ClusterReconciler) cleanupLegacyBootstrapResources() (*ctrl.Result, error) {
	nodeName := builders.BootstrapPodName(r.instance)
	bootstrapPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nodeName,
			Namespace: r.instance.Namespace,
		},
	}
	bootstrapPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      builders.BootstrapPVCName(r.instance),
			Namespace: r.instance.Namespace,
		},
	}

	pod, err := r.client.GetPod(bootstrapPod.Name, bootstrapPod.Namespace)
	if err != nil && !k8serrors.IsNotFound(err) {
		return &ctrl.Result{}, err
	}
	// A node pool named "bootstrap" owns a pod with this name. Deleting it would
	// fight the StatefulSet. The legacy data PVC uses a different name and can
	// still be removed once the cluster is initialized.
	podExists := err == nil && !isStatefulSetPod(&pod)

	// The pod or its PVC may still be the only copy of cluster state. Leave both
	// until a real node pool has formed the cluster.
	if !r.instance.Status.Initialized {
		return &ctrl.Result{}, nil
	}
	if !podExists {
		return r.client.ReconcileResource(bootstrapPVC, reconciler.StateAbsent)
	}

	hold := func(cause error) (*ctrl.Result, error) {
		r.logger.Error(cause, "Keeping legacy bootstrap pod until it can leave the voting configuration", "pod", nodeName)
		r.warnLegacyBootstrapHeld(nodeName, cause)
		return &ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		return hold(err)
	}

	present, err := services.NodeInCluster(clusterClient, nodeName)
	if err != nil {
		return hold(err)
	}

	if present {
		if err := services.AddVotingConfigExclusion(clusterClient, r.logger, nodeName); err != nil {
			return hold(err)
		}
		cfg, err := clusterClient.GetCommittedVotingConfig(r.ctx)
		if err != nil {
			return hold(err)
		}
		if !services.BootstrapLeftVotingConfig(cfg, nodeName) {
			r.logger.Info("Legacy bootstrap node is still a committed voter; keeping the pod", "pod", nodeName)
			r.warnLegacyBootstrapHeld(nodeName, fmt.Errorf("voting configuration still includes %s", nodeName))
			return &ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
	}

	result, err := r.client.ReconcileResource(bootstrapPod, reconciler.StateAbsent)
	if err != nil {
		return result, err
	}

	// The pod is normally still terminating here, so a waiting clear would sit on
	// OpenSearch's 30s wait_for_removal deadline. Clear only once the node has
	// left; otherwise the scaler's voting-config exclusion sweep clears it on a
	// later pass. Never clear without wait here: that can re-admit a still-alive
	// voter. Failures do not fail the reconciler chain. A node that was never a
	// member was not excluded, so there is nothing to clear.
	if present {
		cleared, clearErr := services.ClearVotingConfigExclusionsIfNodeGone(clusterClient, r.logger, nodeName)
		if clearErr != nil {
			r.logger.Error(clearErr, "Failed to clear voting config exclusions after legacy bootstrap removal; the scaler sweep retries", "pod", nodeName)
		} else if !cleared {
			r.logger.Info("Legacy bootstrap node still leaving; its voting config exclusion is cleared by the scaler sweep", "pod", nodeName)
		}
	}

	pvcResult, pvcErr := r.client.ReconcileResource(bootstrapPVC, reconciler.StateAbsent)
	if pvcErr != nil {
		return pvcResult, pvcErr
	}

	r.logger.Info("Removed legacy bootstrap resources", "pod", nodeName)
	return result, nil
}

// warnLegacyBootstrapHeld surfaces a held bootstrap pod on the cluster, since
// the retry is otherwise only visible in the operator log.
func (r *ClusterReconciler) warnLegacyBootstrapHeld(podName string, err error) {
	if r.recorder == nil {
		return
	}
	r.recorder.AnnotatedEventf(r.instance, map[string]string{"cluster-name": r.instance.GetName()}, "Warning", "BootstrapExclusionFailed",
		"Keeping bootstrap pod %s until a non-bootstrap node is in the voting configuration, retrying in 10s: %v", podName, err)
}

// isImmutableFieldChangeError checks if an error is due to immutable field changes in StatefulSet
// The error is already wrapped by the generic reconciler with ImmutableFieldChangeErrorHelp message,
// so we can simply check if the error message contains that constant.
func (r *ClusterReconciler) isImmutableFieldChangeError(err error) bool {
	if err == nil {
		return false
	}
	// The generic reconciler wraps the error with ImmutableFieldChangeErrorHelp message
	// when immutable field changes are detected, so we just need to check for that message
	return strings.Contains(err.Error(), reconciler.ImmutableFieldChangeErrorHelp)
}

// isEmptyDirCluster returns true only if every nodePool is using emptyDir
func (r *ClusterReconciler) isEmptyDirCluster() bool {
	for _, nodePool := range r.instance.Spec.NodePools {
		if nodePool.Persistence == nil {
			return false
		} else if nodePool.Persistence != nil && nodePool.Persistence.EmptyDir == nil {
			return false
		}
	}
	return true
}

// checkForEmptyDirRecovery checks if the cluster has failed and recreates the cluster if needed
func (r *ClusterReconciler) checkForEmptyDirRecovery() (*ctrl.Result, error) {
	lg := log.FromContext(r.ctx)
	// If cluster has not yet initialized, don't do anything
	if !r.instance.Status.Initialized {
		return &ctrl.Result{}, nil
	}

	// If any scaling operation is going on, don't do anything
	for _, nodePool := range r.instance.Spec.NodePools {
		componentStatus := opensearchv1.ComponentStatus{
			Component:   "Scaler",
			Description: nodePool.Component,
		}
		comp := r.instance.Status.ComponentsStatus
		_, found := helpers.FindFirstPartial(comp, componentStatus, helpers.GetByDescriptionAndComponent)

		if found {
			return &ctrl.Result{}, nil
		}
	}

	stats, err := r.collectEmptyDirPodStats()
	if err != nil {
		return &ctrl.Result{Requeue: true}, err
	}

	if !emptyDirDataLossSuspected(stats) {
		if err := r.clearEmptyDirRecoveryStatus(); err != nil {
			return &ctrl.Result{Requeue: true}, err
		}
		return &ctrl.Result{}, nil
	}

	clusterName := r.instance.Name
	clusterNamespace := r.instance.Namespace
	annotations := map[string]string{"cluster-name": clusterName}
	now := time.Now().UTC()
	firstObserved, hasObservation := emptyDirRecoveryFirstObserved(r.instance.Status.ComponentsStatus)

	if !hasObservation {
		componentStatus := opensearchv1.ComponentStatus{
			Component:   emptyDirRecoveryComponent,
			Status:      emptyDirRecoveryStatusPending,
			Description: now.Format(time.RFC3339),
		}
		err := r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
			instance.Status.ComponentsStatus = append(
				removeComponentStatusesByComponent(instance.Status.ComponentsStatus, emptyDirRecoveryComponent),
				componentStatus,
			)
		})
		if err != nil {
			lg.Error(err, "Failed to update emptyDir recovery status")
			return &ctrl.Result{Requeue: true}, err
		}
		r.recorder.AnnotatedEventf(
			r.instance,
			annotations,
			"Warning",
			"EmptyDirRecovery",
			"Detected emptyDir data loss for cluster %s/%s (pods missing or recreated with a fresh emptyDir); waiting %s before recreating cluster to avoid acting on transient failures",
			clusterNamespace,
			clusterName,
			emptyDirRecoveryGracePeriod,
		)
		return &ctrl.Result{Requeue: true, RequeueAfter: emptyDirRecoveryGracePeriod}, nil
	}

	if now.Sub(firstObserved) < emptyDirRecoveryGracePeriod {
		remaining := emptyDirRecoveryGracePeriod - now.Sub(firstObserved)
		return &ctrl.Result{Requeue: true, RequeueAfter: remaining}, nil
	}

	lg.Info(fmt.Sprintf("Detected sustained emptyDir data loss for cluster %s in ns %s", clusterName, clusterNamespace))
	lg.Info("Deleting all sts, dashboards and securityconfig job to re-create cluster")
	r.recorder.AnnotatedEventf(
		r.instance,
		annotations,
		"Warning",
		"EmptyDirRecovery",
		"Recreating emptyDir cluster %s/%s after data loss remained for %s",
		clusterNamespace,
		clusterName,
		emptyDirRecoveryGracePeriod,
	)

	for _, nodePool := range r.instance.Spec.NodePools {
		err := helpers.DeleteSTSForNodePool(r.ctx, r.client, nodePool, clusterName, clusterNamespace)
		if err != nil {
			lg.Error(err, fmt.Sprintf("Failed to delete sts for nodePool %s", nodePool.Component))
			return &ctrl.Result{Requeue: true}, err
		}
	}

	// Also Delete Dashboards deployment so .kibana index can be recreated when cluster is started again
	if r.instance.Spec.Dashboards.Enable {
		err := helpers.DeleteDashboardsDeployment(r.ctx, r.client, clusterName, clusterNamespace)
		if err != nil {
			lg.Error(err, "Failed to delete OSD pod")
			return &ctrl.Result{Requeue: true}, err
		}
		// Dashboards deployment will be recreated normally through the reconcile cycle
	}

	err = r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.Initialized = false
		instance.Status.ComponentsStatus = removeComponentStatusesByComponent(instance.Status.ComponentsStatus, emptyDirRecoveryComponent)
	})
	if err != nil {
		lg.Error(err, "Failed to update cluster status")
		return &ctrl.Result{Requeue: true}, err
	}

	// Delete the job after setting initialized to false
	// So the pod is not created with partial config commands
	err = helpers.DeleteSecurityUpdateJob(r.client, clusterName, clusterNamespace)
	if err != nil {
		lg.Error(err, "Failed to delete security update job")
		return &ctrl.Result{Requeue: true}, err
	}

	return &ctrl.Result{}, nil
}

func (r *ClusterReconciler) collectEmptyDirPodStats() (emptyDirPodStats, error) {
	var stats emptyDirPodStats
	var uidUpdates []opensearchv1.ComponentStatus
	now := time.Now().UTC()
	clusterName := r.instance.Name
	clusterNamespace := r.instance.Namespace

	for _, nodePool := range r.instance.Spec.NodePools {
		if !helpers.HasDataRole(&nodePool) && !helpers.HasManagerRole(&nodePool) {
			continue
		}

		sts, err := helpers.GetSTSForNodePool(r.client, nodePool, clusterName, clusterNamespace)
		if err != nil {
			return emptyDirPodStats{}, err
		}

		pods, err := helpers.ListPodsForNodePool(r.client, r.instance, &nodePool)
		if err != nil {
			return emptyDirPodStats{}, err
		}

		existingPods, poolUIDUpdates := classifyEmptyDirPods(pods, r.instance.Status.ComponentsStatus, now)
		uidUpdates = append(uidUpdates, poolUIDUpdates...)

		if helpers.HasDataRole(&nodePool) {
			stats.totalDataPods += *sts.Spec.Replicas
			stats.existingDataPods += int32(existingPods)
		}

		if helpers.HasManagerRole(&nodePool) {
			stats.totalMasterPods += *sts.Spec.Replicas
			stats.existingMasterPods += int32(existingPods)
		}
	}

	if len(uidUpdates) > 0 {
		if err := r.persistEmptyDirPodUIDs(uidUpdates); err != nil {
			return emptyDirPodStats{}, err
		}
	}

	return stats, nil
}

// persistEmptyDirPodUIDs records the last known-good UID for pods that are currently
// Ready, so a later reconcile can tell a recreated pod (new UID, fresh emptyDir) apart
// from the same pod merely flapping ready/not-ready.
func (r *ClusterReconciler) persistEmptyDirPodUIDs(updates []opensearchv1.ComponentStatus) error {
	return r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		for _, update := range updates {
			instance.Status.ComponentsStatus = upsertComponentStatus(instance.Status.ComponentsStatus, update)
		}
	})
}

func (r *ClusterReconciler) clearEmptyDirRecoveryStatus() error {
	currentStatus := opensearchv1.ComponentStatus{Component: emptyDirRecoveryComponent}
	_, found := helpers.FindFirstPartial(r.instance.Status.ComponentsStatus, currentStatus, helpers.GetByComponent)
	if !found {
		return nil
	}

	return r.client.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(r.instance), func(instance *opensearchv1.OpenSearchCluster) {
		instance.Status.ComponentsStatus = removeComponentStatusesByComponent(instance.Status.ComponentsStatus, emptyDirRecoveryComponent)
	})
}

func (r *ClusterReconciler) handlePDB(nodePool *opensearchv1.NodePool) (*ctrl.Result, error) {
	pdb := policyv1.PodDisruptionBudget{}

	if nodePool.Pdb != nil && nodePool.Pdb.Enable {
		// Check if provided parameters are valid. Invalid PDB config is a
		// permanent spec error — skip PDB creation and continue so scaler /
		// upgrade / restart are not blocked indefinitely.
		if (nodePool.Pdb.MinAvailable != nil && nodePool.Pdb.MaxUnavailable != nil) || (nodePool.Pdb.MinAvailable == nil && nodePool.Pdb.MaxUnavailable == nil) {
			msg := "please provide only one parameter (minAvailable OR maxUnavailable) in order to configure a PodDisruptionBudget"
			r.logger.Info(msg, "nodePool", nodePool.Component)
			annotations := map[string]string{"cluster-name": r.instance.GetName()}
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "PDB", "%s (nodePool %s)", msg, nodePool.Component)
			return &ctrl.Result{}, nil
		}
		pdb = helpers.ComposePDB(r.instance, nodePool)
		if err := ctrl.SetControllerReference(r.instance, &pdb, r.client.Scheme()); err != nil {
			return &ctrl.Result{}, err
		}

		return r.client.ReconcileResource(&pdb, reconciler.StatePresent)
	} else {
		// Make sure any existing PDB is removed if the feature is not enabled
		pdb = policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{
				Name:       r.instance.Name + "-" + nodePool.Component + "-pdb",
				Namespace:  r.instance.Namespace,
				Finalizers: r.instance.Finalizers,
			},
		}
		return r.client.ReconcileResource(&pdb, reconciler.StateAbsent)
	}
}

func (r *ClusterReconciler) maybeUpdateVolumes(existing *appsv1.StatefulSet, nodePool opensearchv1.NodePool) error {
	// Use default if DiskSize is zero (not set)
	nodePoolDiskSize := nodePool.DiskSize
	if nodePoolDiskSize.IsZero() {
		nodePoolDiskSize = builders.DefaultDiskSize
	}

	// If we are changing from ephemeral storage to persistent
	// just delete the statefulset and let it be recreated
	if len(existing.Spec.VolumeClaimTemplates) < 1 {
		if err := r.deleteSTSWithOrphan(existing); err != nil {
			return err
		}
		return nil
	}

	existingDisk := lo.FromPtr(existing.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage())

	if existingDisk.Equal(nodePoolDiskSize) {
		return nil
	}

	r.logger.Info("Disk sizes differ for nodePool", "nodePool", nodePool.Component, "current", existingDisk.String(), "desired", nodePoolDiskSize.String())
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "PVC", "Starting to resize PVC %s/%s from %s to  %s ", existing.Namespace, existing.Name, existingDisk.String(), nodePoolDiskSize.String())
	// To update the PVCs we need to temporarily delete the StatefulSet while allowing the pods to continue to run
	if err := r.deleteSTSWithOrphan(existing); err != nil {
		return err
	}

	// Identify the PVC for each statefulset pod and patch with the new size
	for i := 0; i < int(lo.FromPtrOr(existing.Spec.Replicas, 1)); i++ {
		clusterName := r.instance.Name
		claimName := fmt.Sprintf("data-%s-%s-%d", clusterName, nodePool.Component, i)
		pvc, err := r.client.GetPVC(claimName, existing.Namespace)
		if err != nil {
			r.logger.Info("Failed to get pvc" + pvc.Name)
			return err
		}

		pvc.Spec.Resources.Requests["storage"] = nodePoolDiskSize

		if err := r.client.UpdatePVC(&pvc); err != nil {
			r.logger.Error(err, fmt.Sprintf("Failed to resize statefulset pvc %s", pvc.Name))
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "PVC", "Failed to Resize %s/%s", existing.Namespace, existing.Name)
			return err
		}
	}
	return nil
}

// recreateSTSForImmutableFieldChange deletes the existing StatefulSet while orphaning its pods and
// creates the desired one in its place. A Warning event is emitted only after both steps succeed.
// When the pod template changed, adopted pods keep their old controller-revision-hash. The rolling
// restart reconciler then restarts each of them once, unless an OpenSearch version upgrade is
// already in progress, in which case the upgrade reconciler restarts them.
func (r *ClusterReconciler) recreateSTSForImmutableFieldChange(existing *appsv1.StatefulSet, sts *appsv1.StatefulSet) (*ctrl.Result, error) {
	r.logger.Info(fmt.Sprintf("Detected immutable field change error, recreating StatefulSet %s/%s", sts.Namespace, sts.Name))
	// Delete StatefulSet with orphan (pods remain) - following maybeUpdateVolumes pattern
	if err := r.deleteSTSWithOrphan(existing); err != nil {
		return &ctrl.Result{}, err
	}
	// Reconcile resource again to create the new StatefulSet
	result, err := r.client.ReconcileResource(sts, reconciler.StatePresent)
	if err != nil {
		return result, err
	}
	if r.recorder != nil {
		annotations := map[string]string{"cluster-name": r.instance.GetName()}
		r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "StatefulSetRecreated",
			"%s", r.statefulSetRecreatedMessage(existing, sts))
	}
	return result, nil
}

func (r *ClusterReconciler) statefulSetRecreatedMessage(existing, sts *appsv1.StatefulSet) string {
	reason := "an immutable field changed"
	if !reflect.DeepEqual(statefulSetSelectorLabels(existing), statefulSetSelectorLabels(sts)) {
		reason = "its selector changed (a StatefulSet created by operator 2.x is being adopted after the API group migration)"
	}
	message := fmt.Sprintf("StatefulSet %s/%s recreated because %s", sts.Namespace, sts.Name, reason)
	if reflect.DeepEqual(existing.Spec.Template, sts.Spec.Template) {
		return message
	}
	if r.openSearchUpgradeInProgress() {
		return message + "; its pods will be restarted by the in-progress OpenSearch version upgrade"
	}
	return message + "; its pods will be rolling-restarted once to pick up the new pod template"
}

func statefulSetSelectorLabels(sts *appsv1.StatefulSet) map[string]string {
	if sts == nil || sts.Spec.Selector == nil {
		return nil
	}
	return sts.Spec.Selector.MatchLabels
}

func (r *ClusterReconciler) openSearchUpgradeInProgress() bool {
	return r.instance.Status.Version != "" && r.instance.Status.Version != r.instance.Spec.General.Version
}

func (r *ClusterReconciler) deleteSTSWithOrphan(existing *appsv1.StatefulSet) error {
	r.logger.Info("Deleting statefulset while orphaning pods " + existing.Name)
	if err := r.client.DeleteStatefulSet(existing, true); err != nil {
		r.logger.Info("Failed to delete statefulset" + existing.Name)
		return err
	}
	return nil
}

// updateOrphanedPodLabels updates labels on orphaned pods to match the new StatefulSet's selector
// This ensures they can be adopted by the new StatefulSet and counted correctly by ReadyReplicasForNodePool
func (r *ClusterReconciler) updateOrphanedPodLabels(oldSTS *appsv1.StatefulSet, newSTS *appsv1.StatefulSet, nodePool *opensearchv1.NodePool) error {
	// Get the old selector labels
	oldSelector := oldSTS.Spec.Selector.MatchLabels
	// Get the new selector labels
	newSelector := newSTS.Spec.Selector.MatchLabels

	// If labels haven't changed, no need to update
	if reflect.DeepEqual(oldSelector, newSelector) {
		return nil
	}

	// List pods that match the old selector (orphaned pods)
	oldSelectorMap := make(map[string]string)
	for k, v := range oldSelector {
		oldSelectorMap[k] = v
	}
	selector := labels.SelectorFromSet(oldSelectorMap)
	podList, err := r.client.ListPods(&client.ListOptions{
		Namespace:     oldSTS.Namespace,
		LabelSelector: selector,
	})
	if err != nil {
		return fmt.Errorf("failed to list orphaned pods: %w", err)
	}

	// Update labels on each orphaned pod to match the new selector
	for _, pod := range podList.Items {
		// Skip pods that are being deleted
		if pod.DeletionTimestamp != nil {
			continue
		}
		// Merge new selector labels and StatefulSet labels
		labelsToUpdate := make(map[string]string)
		for k, v := range newSelector {
			labelsToUpdate[k] = v
		}
		// Also update any other labels that might have changed
		for k, v := range newSTS.Labels {
			labelsToUpdate[k] = v
		}
		if err := r.client.UpdatePodLabels(&pod, labelsToUpdate); err != nil {
			r.logger.Error(err, "Failed to update pod labels", "pod", pod.Name)
			// Continue with other pods even if one fails
			continue
		}
		r.logger.Info("Updated labels on orphaned pod", "pod", pod.Name, "oldLabels", oldSelector, "newLabels", newSelector)
	}

	return nil
}
