package reconcilers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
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
// so voting-config calls in removeBootstrapPod hit httpmock instead of the network.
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

	// Create bootstrap PVC for persistent storage
	bootstrapPVC := builders.NewBootstrapPVC(r.instance)
	result.CombineErr(ctrl.SetControllerReference(r.instance, bootstrapPVC, r.client.Scheme()))

	bootstrapPod := builders.NewBootstrapPod(r.instance, r.reconcilerContext.Volumes, r.reconcilerContext.VolumeMounts)
	result.CombineErr(ctrl.SetControllerReference(r.instance, bootstrapPod, r.client.Scheme()))
	if r.instance.Status.Initialized {
		// Exclude bootstrap from voting before deletion so small master pools do not lose quorum.
		result.Combine(r.removeBootstrapPod(bootstrapPod))
		result.Combine(r.client.ReconcileResource(bootstrapPVC, reconciler.StateAbsent))
	} else {
		result.Combine(r.client.ReconcileResource(bootstrapPVC, reconciler.StatePresent))
		result.Combine(r.reconcileBootstrapPod(bootstrapPod))
	}

	var terminalErrs []error
	for _, nodePool := range r.instance.Spec.NodePools {
		headlessService := builders.NewHeadlessServiceForNodePool(r.instance, &nodePool)
		result.CombineErr(ctrl.SetControllerReference(r.instance, headlessService, r.client.Scheme()))
		result.Combine(r.client.ReconcileResource(headlessService, reconciler.StatePresent))

		stsResult, err := r.reconcileNodeStatefulSet(nodePool, username)
		if IsTerminal(err) {
			terminalErrs = append(terminalErrs, err)
			err = nil
		}
		result.Combine(stsResult, err)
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

	return result.Result, withTerminalErrors(result.Err, terminalErrs)
}

// withTerminalErrors returns err if it is set, and the terminal errors otherwise. It doesn't
// combine them, because errors.As looks inside combined errors: err would count as terminal
// too and the reconcile chain would run past it.
func withTerminalErrors(err error, terminalErrs []error) error {
	if err != nil {
		return err
	}
	return AsTerminal(errors.Join(terminalErrs...))
}

func (r *ClusterReconciler) reconcileNodeStatefulSet(nodePool opensearchv1.NodePool, username string) (*ctrl.Result, error) {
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
	if err := ctrl.SetControllerReference(r.instance, sts, r.client.Scheme()); err != nil {
		return &ctrl.Result{}, err
	}

	// First ensure that the statefulset exists
	result, err := r.client.ReconcileResource(sts, reconciler.StateCreated)
	if err != nil || result != nil {
		return result, err
	}

	// Next get the existing statefulset
	existing, err := r.client.GetStatefulSet(sts.Name, sts.Namespace)

	if err != nil {
		return result, err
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

	pvcs, err := r.listDataPVCs(existing)
	if err != nil {
		r.logger.Error(err, "Failed to list PVCs for statefulset "+existing.Name)
		return err
	}

	// Resize the PVCs before deleting the StatefulSet. The recreated StatefulSet already has the
	// new size in its template, so a failed resize would not be noticed or retried afterwards.
	// One PVC that can't be resized (no volume expansion, or not Bound yet) must not keep the
	// others at the old size, so try them all.
	var resizeErrs []error
	for i := range pvcs {
		pvc := &pvcs[i]
		// A PVC can't shrink, so skip any that are already at least the desired size.
		if pvc.Spec.Resources.Requests.Storage().Cmp(nodePoolDiskSize) >= 0 {
			continue
		}
		if pvc.Spec.Resources.Requests == nil {
			pvc.Spec.Resources.Requests = corev1.ResourceList{}
		}
		pvc.Spec.Resources.Requests[corev1.ResourceStorage] = nodePoolDiskSize

		if err := r.client.UpdatePVC(pvc); err != nil {
			r.logger.Error(err, fmt.Sprintf("Failed to resize statefulset pvc %s", pvc.Name))
			r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "PVC", "Failed to Resize %s/%s", existing.Namespace, pvc.Name)
			resizeErrs = append(resizeErrs, fmt.Errorf("resize pvc %s/%s: %w", pvc.Namespace, pvc.Name, err))
		}
	}
	if len(resizeErrs) > 0 {
		// Keep the StatefulSet so the resize is retried. A terminal error lets the rest of
		// the reconcile chain run, and the chain requeues every 30s.
		return AsTerminal(errors.Join(resizeErrs...))
	}

	// The volume claim template is immutable, so delete the StatefulSet while leaving its pods
	// running and let it be recreated with the new size.
	return r.deleteSTSWithOrphan(existing)
}

// listDataPVCs returns the PVCs created from the StatefulSet's data volume claim template. It
// matches them by name rather than by ordinal, so PVCs at or above spec.replicas that a
// scale-down left behind are included.
func (r *ClusterReconciler) listDataPVCs(sts *appsv1.StatefulSet) ([]corev1.PersistentVolumeClaim, error) {
	list, err := r.client.ListPVCs(&client.ListOptions{Namespace: sts.Namespace})
	if err != nil {
		return nil, err
	}

	prefix := fmt.Sprintf("%s-%s-", sts.Spec.VolumeClaimTemplates[0].Name, sts.Name)
	var pvcs []corev1.PersistentVolumeClaim
	for _, pvc := range list.Items {
		ordinal, found := strings.CutPrefix(pvc.Name, prefix)
		// The ordinal check keeps "data-os-nodes-hot-0" out of the "nodes" pool.
		if !found || !isOrdinal(ordinal) {
			continue
		}
		pvcs = append(pvcs, pvc)
	}
	// The cached list has no stable order.
	slices.SortFunc(pvcs, func(a, b corev1.PersistentVolumeClaim) int {
		return strings.Compare(a.Name, b.Name)
	})
	return pvcs, nil
}

func isOrdinal(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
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

// reconcileBootstrapPod creates the bootstrap pod if it is missing and recreates
// it only when the operator's last-applied spec has changed. Live spec drift from
// admission controllers (LimitRange, mutating webhooks) is ignored so the pod is
// not deleted in a loop. See https://github.com/opensearch-project/opensearch-k8s-operator/issues/1364
func (r *ClusterReconciler) reconcileBootstrapPod(desiredPod *corev1.Pod) (*ctrl.Result, error) {
	existingPod, err := r.client.GetPod(desiredPod.Name, desiredPod.Namespace)
	if err != nil && !k8serrors.IsNotFound(err) {
		return &ctrl.Result{}, err
	}

	if k8serrors.IsNotFound(err) {
		r.logger.Info("Creating bootstrap pod", "pod", desiredPod.Name)
		return r.client.ReconcileResource(desiredPod, reconciler.StateCreated)
	}

	if existingPod.DeletionTimestamp != nil {
		return &ctrl.Result{Requeue: true, RequeueAfter: 2 * time.Second}, nil
	}

	if !util.BootstrapPodNeedsRecreation(&existingPod, desiredPod) {
		return &ctrl.Result{}, nil
	}

	r.logger.Info("Bootstrap pod spec changed, recreating pod", "pod", desiredPod.Name)
	return r.recreateBootstrapPod(&existingPod, desiredPod)
}

// removeBootstrapPod excludes the bootstrap node from the voting configuration before
// deleting it, so that a 1-master (or even-count) pool does not lose quorum when the
// bootstrap voter that formed the cluster is removed.
//
// Client/POST failures return RequeueAfter without an error so ClusterReconciler
// does not fail the whole reconcile chain (scaler/upgrade/restart still run). The
// bootstrap pod is left in place until the exclusion succeeds.
func (r *ClusterReconciler) removeBootstrapPod(bootstrapPod *corev1.Pod) (*ctrl.Result, error) {
	_, err := r.client.GetPod(bootstrapPod.Name, bootstrapPod.Namespace)
	if k8serrors.IsNotFound(err) {
		return &ctrl.Result{}, nil
	}
	if err != nil {
		return &ctrl.Result{}, err
	}

	clusterClient, err := util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if err != nil {
		r.logger.Error(err, "Failed to create OpenSearch client before bootstrap removal; will retry")
		r.warnBootstrapExclusionFailed(bootstrapPod.Name, err)
		return &ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	nodeName := builders.BootstrapPodName(r.instance)
	if err := services.AddVotingConfigExclusion(clusterClient, r.logger, nodeName); err != nil {
		r.logger.Error(err, "Failed to add voting config exclusion for bootstrap pod; will retry", "pod", nodeName)
		r.warnBootstrapExclusionFailed(nodeName, err)
		return &ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	result, err := r.client.ReconcileResource(bootstrapPod, reconciler.StateAbsent)
	if err != nil {
		return result, err
	}

	// The pod is normally still terminating here, so a waiting clear would sit on
	// OpenSearch's 30s wait_for_removal deadline. Clear only once the node has
	// left; otherwise the scaler's voting-config exclusion sweep clears it on a
	// later pass. Never clear without wait here: that can re-admit a still-alive
	// voter. Failures do not fail the reconciler chain.
	cleared, clearErr := services.ClearVotingConfigExclusionsIfNodeGone(clusterClient, r.logger, nodeName)
	if clearErr != nil {
		r.logger.Error(clearErr, "Failed to clear voting config exclusions after bootstrap removal; the scaler sweep retries", "pod", nodeName)
	} else if !cleared {
		r.logger.Info("Bootstrap node still leaving; its voting config exclusion is cleared by the scaler sweep", "pod", nodeName)
	}

	r.logger.Info("Removed bootstrap pod after voting config exclusion", "pod", nodeName)
	return result, nil
}

// warnBootstrapExclusionFailed surfaces a held bootstrap pod on the cluster, since
// the retry is otherwise only visible in the operator log.
func (r *ClusterReconciler) warnBootstrapExclusionFailed(podName string, err error) {
	if r.recorder == nil {
		return
	}
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "BootstrapExclusionFailed",
		"Keeping bootstrap pod %s until it is excluded from the voting configuration, retrying in 10s: %v", podName, err)
}

func (r *ClusterReconciler) recreateBootstrapPod(existingPod *corev1.Pod, desiredPod *corev1.Pod) (*ctrl.Result, error) {
	if err := r.client.DeletePod(existingPod); err != nil {
		r.logger.Error(err, "Failed to delete existing bootstrap pod", "pod", desiredPod.Name)
		return &ctrl.Result{}, err
	}
	if err := r.client.WaitForPodDeletion(desiredPod.Name, desiredPod.Namespace); err != nil {
		r.logger.Error(err, "Timeout waiting for bootstrap pod deletion", "pod", desiredPod.Name)
		return &ctrl.Result{}, err
	}

	r.logger.Info("Creating new bootstrap pod with updated spec", "pod", desiredPod.Name)
	return r.client.ReconcileResource(desiredPod, reconciler.StateCreated)
}
