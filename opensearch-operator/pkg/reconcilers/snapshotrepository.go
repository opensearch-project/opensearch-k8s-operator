package reconcilers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/requests"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/services"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/util"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const snapshotRepositoryReconcilerName = "snapshot_repository"

var errSecretValueNotFound = errors.New("secret value not found")

type SnapshotRepositoryReconciler struct {
	client k8s.K8sClient
	ReconcilerOptions
	ctx      context.Context
	osClient *services.OsClusterClient
	recorder record.EventRecorder
	instance *opensearchv1.OpenSearchCluster
	logger   logr.Logger
}

func NewSnapshotRepositoryReconciler(
	client client.Client,
	ctx context.Context,
	recorder record.EventRecorder,
	instance *opensearchv1.OpenSearchCluster,
	opts ...ReconcilerOption,
) *SnapshotRepositoryReconciler {
	options := ReconcilerOptions{}
	options.apply(opts...)
	return &SnapshotRepositoryReconciler{
		client:            k8s.NewK8sClient(client, ctx, reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", snapshotRepositoryReconcilerName))),
		ReconcilerOptions: options,
		ctx:               ctx,
		recorder:          recorder,
		instance:          instance,
		logger:            log.FromContext(ctx).WithValues("reconciler", snapshotRepositoryReconcilerName),
	}
}

func (r *SnapshotRepositoryReconciler) Name() string { return snapshotRepositoryReconcilerName }

func (r *SnapshotRepositoryReconciler) Reconcile() (ctrl.Result, error) {
	if len(r.instance.Spec.General.SnapshotRepositories) == 0 {
		// Skip reconcile if no repositories are configured
		return ctrl.Result{}, nil
	}
	var reason string
	var retErr error

	// Check cluster is ready
	if r.instance.Status.Phase != opensearchv1.PhaseRunning {
		r.logger.Info("opensearch cluster is not running, requeueing")
		reason = "waiting for opensearch cluster status to be running"
		r.recorder.Event(r.instance, "Normal", opensearchPending, reason)
		retResult := ctrl.Result{
			Requeue:      true,
			RequeueAfter: 10 * time.Second,
		}
		return retResult, nil
	}

	r.osClient, retErr = util.CreateClientForCluster(r.client, r.ctx, r.instance, r.osClientTransport)
	if retErr != nil {
		reason = "error creating opensearch client"
		r.recorder.Event(r.instance, "Warning", opensearchError, reason)
		return ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}, retErr
	}

	var lastErr error
	waitingForSecret := false
	// Go through configured repositories and reconcile them
	for _, snapshotRepository := range r.instance.Spec.General.SnapshotRepositories {
		err := r.ReconcileRepository(&snapshotRepository)
		if errors.Is(err, errSecretValueNotFound) {
			waitingForSecret = true
		} else if err != nil {
			lastErr = err
		}
	}
	// Requeue if reconcile failed for at least one repository
	if lastErr != nil {
		return ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}, lastErr
	} else if waitingForSecret {
		return ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}, nil
	} else {
		return ctrl.Result{}, nil
	}
}

func (r *SnapshotRepositoryReconciler) ReconcileRepository(repoConfig *opensearchv1.SnapshotRepoConfig) error {
	newSnapshotRepository, err := r.mapSnapshotRepository(repoConfig)
	if err != nil {
		reason := fmt.Sprintf("failed to resolve settings of snapshot repository %s: %v", repoConfig.Name, err)
		r.logger.Error(err, "failed to resolve snapshot repository settings", "repository", repoConfig.Name)
		r.recorder.Event(r.instance, "Warning", opensearchError, reason)
		return err
	}

	existingRepository, retErr := services.GetSnapshotRepository(r.ctx, r.osClient, repoConfig.Name)
	if retErr != nil && retErr != services.ErrRepoNotFound {
		reason := "failed to get snapshot repository from Opensearch API"
		r.logger.Error(retErr, reason)
		r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
		return retErr
	}
	if errors.Is(retErr, services.ErrRepoNotFound) {
		// create new snapshot repository
		r.logger.V(1).Info(fmt.Sprintf("snapshot repository %s not found, creating.", repoConfig.Name))
		retErr = services.CreateSnapshotRepository(r.ctx, r.osClient, repoConfig.Name, newSnapshotRepository)
		if retErr != nil {
			reason := "failed to create snapshot repository"
			r.logger.Error(retErr, reason)
			r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
			return retErr
		}
		r.recorder.Event(r.instance, "Normal", opensearchAPIUpdated, "snapshot repository created in opensearch")
	} else {
		// update existing if needed
		shouldUpdate, err := services.ShouldUpdateSnapshotRepository(r.ctx, newSnapshotRepository, *existingRepository)
		if err != nil {
			reason := "failed to compare snapshot repository for changes"
			r.logger.Error(retErr, reason)
			r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
			return err
		}
		if shouldUpdate {
			err := services.UpdateSnapshotRepository(r.ctx, r.osClient, repoConfig.Name, newSnapshotRepository)
			if err != nil {
				reason := "failed to update snapshot repository"
				r.logger.Error(retErr, reason)
				r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
			} else {
				r.recorder.Event(r.instance, "Normal", opensearchAPIUpdated, "snapshot repository updated in opensearch")
			}
			return err
		}
	}
	return nil
}

func (r *SnapshotRepositoryReconciler) Delete() error {
	// this is only called if the entire cluster is deleted, no need to explictly delete the snapshot repositories
	return nil
}

// mapSnapshotRepository builds the API request, with the settings from SettingsFrom resolved.
func (r *SnapshotRepositoryReconciler) mapSnapshotRepository(repository *opensearchv1.SnapshotRepoConfig) (requests.SnapshotRepository, error) {
	settings := maps.Clone(repository.Settings)
	if settings == nil {
		settings = map[string]string{}
	}
	for _, name := range slices.Sorted(maps.Keys(repository.SettingsFrom)) {
		ref := repository.SettingsFrom[name].SecretKeyRef
		optional := ptr.Deref(ref.Optional, false)
		secret, err := r.client.GetSecret(ref.Name, r.instance.Namespace)
		if err != nil && !k8serrors.IsNotFound(err) {
			return requests.SnapshotRepository{}, fmt.Errorf("setting %s: %w", name, err)
		}
		value, ok := secret.Data[ref.Key]
		if !ok {
			if optional {
				continue
			}
			return requests.SnapshotRepository{}, fmt.Errorf("setting %s: %w: key %s in secret %s", name, errSecretValueNotFound, ref.Key, ref.Name)
		}
		settings[name] = string(value)
	}
	return requests.SnapshotRepository{Type: repository.Type, Settings: settings}, nil
}
