/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/util"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"

	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	opsterv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/v1"
)

// OpenSearchClusterReconciler reconciles a OpenSearchCluster object
// Now reconciles opensearch.org/v1 API group (new API) instead of opensearch.opster.io/v1 (old API)
// Per-request state (cluster instance and logger) is kept off this struct so
// MaxConcurrentReconciles > 1 cannot leak state between in-flight reconciles.
type OpenSearchClusterReconciler struct {
	client.Client
	Scheme                           *runtime.Scheme
	Recorder                         record.EventRecorder
	SkipClusterRoleBindingManagement bool
	NodeAttributesClusterRoleName    string
	// osClientTransport overrides the OpenSearch HTTP transport; only set by tests.
	osClientTransport http.RoundTripper
	// failedPasses counts back-to-back passes ending in a reconciler error, per cluster.
	// In memory only, so an operator restart resets it.
	failedPasses sync.Map
	// absentSince records the first and last time each pod UID was seen missing
	// from _cat/nodes, per cluster. In memory only, so an operator restart
	// starts the grace again.
	absentSince sync.Map
}

//+kubebuilder:rbac:groups=opensearch.org,resources=opensearchclusters,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=opensearch.org,resources=opensearchclusters/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=opensearch.org,resources=opensearchclusters/finalizers,verbs=update
//+kubebuilder:rbac:groups=opensearch.opster.io,resources=opensearchclusters,verbs=get;list;watch
//+kubebuilder:rbac:groups=opensearch.opster.io,resources=opensearchclusters/status,verbs=get
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=statefulsets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;update;patch
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,resourceNames=opensearch-node-attributes,verbs=bind

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the OpenSearchCluster object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (r *OpenSearchClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("cluster", req.NamespacedName, "apiGroup", "opensearch.org/v1")
	logger.Info("Reconciling OpenSearchCluster (opensearch.org/v1)")
	myFinalizerName := "Opensearch"

	// Try to get new API group resource first
	instance := &opensearchv1.OpenSearchCluster{}
	err := r.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		if errors.IsNotFound(err) {
			// If new API group resource not found, check if old one exists (for backward compatibility during migration)
			oldInstance := &opsterv1.OpenSearchCluster{}
			if err := r.Get(ctx, req.NamespacedName, oldInstance); err == nil {
				// Old instance exists but new one doesn't - migration controller should handle this
				// Just requeue to let migration controller create the new one
				logger.Info("Old API group resource exists, waiting for migration", "name", req.Name)
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	/// ------ check if CRD has been deleted ------ ///
	///	if ns deleted, delete the associated resources ///
	if instance.DeletionTimestamp.IsZero() {
		if !helpers.ContainsString(instance.GetFinalizers(), myFinalizerName) {
			// Use RetryOnConflict to update finalizer to handle any changes to resource
			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
					return err
				}
				return patchMetadata(ctx, r.Client, instance, func() {
					controllerutil.AddFinalizer(instance, myFinalizerName)
				})
			})
			if err != nil {
				return ctrl.Result{}, err
			}
		}
	} else {
		if helpers.ContainsString(instance.GetFinalizers(), myFinalizerName) {
			// our finalizer is present, so lets handle any external dependency
			if result, err := r.deleteExternalResources(ctx, instance, logger); err != nil {
				// if fail to delete the external dependency here, return with error
				// so that it can be retried
				return result, err
			}

			// remove our finalizer from the list and update it.
			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
					return err
				}
				return patchMetadata(ctx, r.Client, instance, func() {
					controllerutil.RemoveFinalizer(instance, myFinalizerName)
				})
			})
			if err != nil {
				return ctrl.Result{}, err
			}

			helpers.DeleteClusterMetrics(req.Namespace, instance.Name)
			r.failedPasses.Delete(req.NamespacedName)
		}
		return ctrl.Result{}, nil
	}

	/// if crd not deleted started phase 1
	if instance.Status.Phase == "" {
		instance.Status.Phase = opensearchv1.PhasePending
	}

	switch instance.Status.Phase {
	case opensearchv1.PhasePending:
		return r.reconcilePhasePending(ctx, instance, logger)
	case opensearchv1.PhaseRunning, opensearchv1.PhaseUpgrading:
		return r.reconcilePhaseRunning(ctx, instance, logger)
	default:
		// NOTHING WILL HAPPEN - DEFAULT
		return ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}, nil
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *OpenSearchClusterReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&opensearchv1.OpenSearchCluster{}). // Watch new API group
		Owns(&corev1.Pod{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&networkingv1.NetworkPolicy{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}

// delete associated cluster resources //
func (r *OpenSearchClusterReconciler) deleteExternalResources(ctx context.Context, instance *opensearchv1.OpenSearchCluster, logger logr.Logger) (ctrl.Result, error) {
	logger.Info("Deleting resources")
	// Run through all sub controllers to delete existing objects
	reconcilerContext := reconcilers.NewReconcilerContext(r.Recorder, instance, instance.Spec.NodePools)

	tls := reconcilers.NewTLSReconciler(
		r.Client,
		ctx,
		&reconcilerContext,
		instance,
	)
	securityconfig := reconcilers.NewSecurityconfigReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	config := reconcilers.NewConfigurationReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	cluster := reconcilers.NewClusterReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	if r.SkipClusterRoleBindingManagement {
		cluster.DisableClusterRoleBindingManagement()
	}
	cluster.SetNodeAttributesClusterRoleName(r.NodeAttributesClusterRoleName)
	cluster.SetOSClientTransport(r.osClientTransport)
	dashboards := reconcilers.NewDashboardsReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)

	componentReconcilers := []reconcilers.NamedComponentReconciler{
		{Name: tls.Name(), Func: tls.DeleteResources},
		{Name: securityconfig.Name(), Func: securityconfig.DeleteResources},
		{Name: config.Name(), Func: config.DeleteResources},
		{Name: cluster.Name(), Func: cluster.DeleteResources},
		{Name: dashboards.Name(), Func: dashboards.DeleteResources},
	}
	for _, rec := range componentReconcilers {
		result, err := rec.Func()
		if err != nil {
			helpers.ReconcileErrors.WithLabelValues(instance.Namespace, instance.Name, rec.Name).Inc()
			return result, err
		}
		if result.Requeue {
			return result, nil
		}
	}
	logger.Info("Finished deleting resources")
	return ctrl.Result{}, nil
}

func (r *OpenSearchClusterReconciler) reconcilePhasePending(ctx context.Context, instance *opensearchv1.OpenSearchCluster, logger logr.Logger) (ctrl.Result, error) {
	logger.Info("Start reconcile - Phase: PENDING")
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Get(ctx, client.ObjectKeyFromObject(instance), instance); err != nil {
			return err
		}
		instance.Status.Phase = opensearchv1.PhaseRunning
		instance.Status.ComponentsStatus = make([]opensearchv1.ComponentStatus, 0)
		// A CR re-applied over the retained data PVCs of a previous incarnation re-forms that
		// cluster from disk and must not get a bootstrap pod (#1573). Decide this once, before
		// anything is created: once the StatefulSets exist their PVCs exist too, so the check
		// cannot tell a retained cluster from a first bootstrap in progress.
		if !instance.Status.Initialized {
			hasRetained, err := builders.HasRetainedMasterPVC(ctx, r.Client, instance)
			if err != nil {
				return err
			}
			if hasRetained {
				logger.Info("Existing node pool PVCs found, cluster will re-form from disk without a bootstrap pod")
				instance.Status.Initialized = true
			}
		}
		return r.Status().Update(ctx, instance)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

func (r *OpenSearchClusterReconciler) reconcilePhaseRunning(ctx context.Context, instance *opensearchv1.OpenSearchCluster, logger logr.Logger) (ctrl.Result, error) {
	// Update initialized status first. Only set Initialized when all master pods are ready
	// and the OpenSearch cluster API is reachable (cluster has formed). This prevents
	// deleting the bootstrap pod before the cluster has actually bootstrapped, which
	// can happen with parallel pod management when pods report ready before quorum is formed.
	if !instance.Status.Initialized {
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := r.Get(ctx, client.ObjectKeyFromObject(instance), instance); err != nil {
				return err
			}
			// Check if all master pods are ready and have actually joined the OpenSearch cluster
			initialized := builders.AllMastersReady(ctx, r.Client, instance)
			if initialized {
				initialized = util.ClusterHasAllMasters(
					k8s.NewK8sClient(r.Client, ctx),
					ctx,
					instance,
					r.osClientTransport,
					logger,
				)
			}
			instance.Status.Initialized = initialized
			return r.Status().Update(ctx, instance)
		}); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Run through all sub controllers to create or update all needed objects
	reconcilerContext := reconcilers.NewReconcilerContext(r.Recorder, instance, instance.Spec.NodePools)

	tls := reconcilers.NewTLSReconciler(
		r.Client,
		ctx,
		&reconcilerContext,
		instance,
	)
	securityconfig := reconcilers.NewSecurityconfigReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	config := reconcilers.NewConfigurationReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	cluster := reconcilers.NewClusterReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	if r.SkipClusterRoleBindingManagement {
		cluster.DisableClusterRoleBindingManagement()
	}
	cluster.SetNodeAttributesClusterRoleName(r.NodeAttributesClusterRoleName)
	cluster.SetOSClientTransport(r.osClientTransport)
	scaler := reconcilers.NewScalerReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
		reconcilers.WithOSClientTransport(r.osClientTransport),
	)
	dashboards := reconcilers.NewDashboardsReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	upgrade := reconcilers.NewUpgradeReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	restart := reconcilers.NewRollingRestartReconciler(
		r.Client,
		ctx,
		r.Recorder,
		&reconcilerContext,
		instance,
	)
	snapshotrepository := reconcilers.NewSnapshotRepositoryReconciler(
		r.Client,
		ctx,
		r.Recorder,
		instance,
	)

	componentReconcilers := []reconcilers.NamedComponentReconciler{
		{Name: tls.Name(), Func: tls.Reconcile},
		{Name: securityconfig.Name(), Func: securityconfig.Reconcile},
		{Name: config.Name(), Func: config.Reconcile},
		{Name: cluster.Name(), Func: cluster.Reconcile},
		{Name: scaler.Name(), Func: scaler.Reconcile},
		{Name: dashboards.Name(), Func: dashboards.Reconcile},
		{Name: upgrade.Name(), Func: upgrade.Reconcile},
		{Name: restart.Name(), Func: restart.Reconcile},
		{Name: snapshotrepository.Name(), Func: snapshotrepository.Reconcile},
	}

	result, pass := runReconcilerChain(componentReconcilers, instance, logger)
	key := client.ObjectKeyFromObject(instance)
	if pass.Failure != nil {
		failures, _ := r.failedPasses.Load(key)
		pass.ConsecutiveFailures, _ = failures.(int)
		pass.ConsecutiveFailures++
		r.failedPasses.Store(key, pass.ConsecutiveFailures)
	} else {
		r.failedPasses.Delete(key)
	}

	if err := reconcilers.UpdateClusterConditions(r.Client, ctx, instance, r.osClientTransport, pass); err != nil {
		logger.Error(err, "failed to update cluster conditions")
		if pass.Failure == nil {
			return result, err
		}
	}
	if pass.Failure != nil {
		return result, pass.Failure.Err
	}
	if err := r.restartEvictedNode(ctx, instance, logger); err != nil {
		return result, err
	}
	return result, nil
}

// restartEvictedNode deletes one pod that the cluster manager has dropped but
// that is still running. Readiness on /_cluster/health removes it from the
// Service when the node itself can no longer reach a cluster manager. This
// covers the remaining case, where the node's own HTTP layer still looks
// healthy and only an external _cat/nodes view shows that it is gone.
func (r *OpenSearchClusterReconciler) restartEvictedNode(ctx context.Context, instance *opensearchv1.OpenSearchCluster, logger logr.Logger) error {
	latest := &opensearchv1.OpenSearchCluster{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(instance), latest); err != nil {
		return fmt.Errorf("refresh cluster before membership check: %w", err)
	}
	if util.MembershipCheckPaused(latest) {
		return nil
	}

	osClient, err := util.CreateClientForCluster(k8s.NewK8sClient(r.Client, ctx), ctx, latest, r.osClientTransport)
	if err != nil {
		logger.V(1).Info("Skipping evicted-node check, OpenSearch client is unavailable", "error", err.Error())
		return nil
	}
	nodes, err := osClient.CatNodes()
	if err != nil {
		logger.V(1).Info("Skipping evicted-node check, _cat/nodes failed", "error", err.Error())
		return nil
	}

	var pods corev1.PodList
	if err := r.List(ctx, &pods,
		client.InNamespace(latest.Namespace),
		client.MatchingLabels{helpers.ClusterLabel: latest.Name},
	); err != nil {
		return fmt.Errorf("list cluster pods: %w", err)
	}

	emptyDir := util.EmptyDirPodNames(latest, pods.Items)
	var skip map[string]struct{}
	if len(emptyDir) > 0 {
		health, _ := util.GetClusterHealth(k8s.NewK8sClient(r.Client, ctx), ctx, latest, r.osClientTransport, logger)
		if util.SkipEmptyDirRestart(health) {
			skip = emptyDir
		}
	}

	key := latest.Namespace + "/" + latest.Name
	absent := util.AbsentSince{}
	if stored, ok := r.absentSince.Load(key); ok {
		absent = stored.(util.AbsentSince)
	}
	name := util.SelectEvictedPod(pods.Items, nodes, builders.ExpectedNodeNames(latest), time.Now(), util.EvictedNodeGrace, absent, skip)
	r.absentSince.Store(key, absent)
	if name == "" {
		return nil
	}

	logger.Info("Restarting pod absent from the OpenSearch cluster", "pod", name)
	if r.Recorder != nil {
		r.Recorder.Eventf(latest, corev1.EventTypeWarning, "AbsentNode", "Restarting pod %s because it is absent from the OpenSearch cluster", name)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: latest.Namespace}}
	if err := r.Delete(ctx, pod); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete evicted pod %s: %w", name, err)
	}
	return nil
}

func runReconcilerChain(componentReconcilers []reconcilers.NamedComponentReconciler, instance *opensearchv1.OpenSearchCluster, logger logr.Logger) (ctrl.Result, reconcilers.PassResult) {
	const defaultRequeueAfter = 30 * time.Second
	var minRequeueAfter time.Duration
	pass := reconcilers.PassResult{}

	for _, rec := range componentReconcilers {
		result, err := rec.Func()
		if err != nil {
			helpers.ReconcileErrors.WithLabelValues(instance.Namespace, instance.Name, rec.Name).Inc()
			if reconcilers.IsTerminal(err) {
				// Permanent config/validation failure: surface it but keep running
				// later reconcilers (e.g. bad version must not block restart).
				logger.Info("terminal reconciler error, continuing chain", "reconciler", rec.Name, "error", err.Error())
				if pass.Terminal == nil {
					pass.Terminal = &reconcilers.ReconcilerError{Reconciler: rec.Name, Err: err}
				}
				continue
			}
			pass.StoppedBy = rec.Name
			pass.Failure = &reconcilers.ReconcilerError{Reconciler: rec.Name, Err: err}
			return result, pass
		}
		// Requeue=true short-circuits so in-progress scaler/upgrade work is exclusive.
		if result.Requeue {
			pass.StoppedBy = rec.Name
			return result, pass
		}
		// RequeueAfter-only is valid controller-runtime semantics; CombinedResult
		// often produces it. Track the soonest requested delay instead of always
		// falling through to the fixed 30s tick.
		if result.RequeueAfter > 0 {
			if minRequeueAfter == 0 || result.RequeueAfter < minRequeueAfter {
				minRequeueAfter = result.RequeueAfter
			}
		}
	}

	requeueAfter := defaultRequeueAfter
	if minRequeueAfter > 0 && minRequeueAfter < defaultRequeueAfter {
		requeueAfter = minRequeueAfter
	}

	// -------- all resources has been created -----------
	return ctrl.Result{Requeue: true, RequeueAfter: requeueAfter}, pass
}

// patchMetadata applies mutate to obj and sends only the change. A full Update
// makes the operator co-own spec fields and breaks server-side apply (Helm 4).
// The resourceVersion is kept because a merge patch replaces whole lists.
func patchMetadata(ctx context.Context, c client.Client, obj client.Object, mutate func()) error {
	orig := obj.DeepCopyObject().(client.Object)
	mutate()
	return c.Patch(ctx, obj, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}
