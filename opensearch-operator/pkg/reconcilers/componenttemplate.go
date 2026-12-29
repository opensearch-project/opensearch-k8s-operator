package reconcilers

import (
	"context"
	"fmt"
	"time"

	"k8s.io/utils/ptr"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/services"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/util"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	opensearchComponentTemplateExists       = "component template already exists in OpenSearch; not modifying"
	opensearchComponentTemplateNameMismatch = "OpensearchComponentTemplateNameMismatch"
)

type ComponentTemplateReconciler struct {
	client k8s.K8sClient
	ReconcilerOptions
	ctx      context.Context
	osClient *services.OsClusterClient
	recorder record.EventRecorder
	instance *opensearchv1.OpensearchComponentTemplate
	cluster  *opensearchv1.OpenSearchCluster
	logger   logr.Logger
}

func NewComponentTemplateReconciler(
	ctx context.Context,
	client client.Client,
	recorder record.EventRecorder,
	instance *opensearchv1.OpensearchComponentTemplate,
	opts ...ReconcilerOption,
) *ComponentTemplateReconciler {
	options := ReconcilerOptions{}
	options.apply(opts...)
	return &ComponentTemplateReconciler{
		client:            k8s.NewK8sClient(client, ctx, reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", "role"))),
		ReconcilerOptions: options,
		ctx:               ctx,
		recorder:          recorder,
		instance:          instance,
		logger:            log.FromContext(ctx).WithValues("reconciler", "componenttemplate"),
	}
}

func (r *ComponentTemplateReconciler) Reconcile() (result ctrl.Result, err error) {
	var reason string

	defer func() {
		if !ptr.Deref(r.updateStatus, true) {
			return
		}
		// When the reconciler is done, figure out what the state of the resource
		// is and set it in the state field accordingly.
		err := r.client.UdateObjectStatus(r.instance, func(object client.Object) {
			instance := object.(*opensearchv1.OpensearchComponentTemplate)
			instance.Status.Reason = reason
			if err != nil {
				instance.Status.State = opensearchv1.OpensearchComponentTemplateError
			}
			if result.Requeue && result.RequeueAfter == 10*time.Second {
				instance.Status.State = opensearchv1.OpensearchComponentTemplatePending
			}
			if err == nil && result.RequeueAfter == 30*time.Second {
				instance.Status.State = opensearchv1.OpensearchComponentTemplateCreated
			}
			if reason == opensearchComponentTemplateExists && ptr.Deref(instance.Status.ExistingComponentTemplate, false) {
				instance.Status.State = opensearchv1.OpensearchComponentTemplateIgnored
			}
		})

		if err != nil {
			r.logger.Error(err, "failed to update status")
		}
	}()

	if r.instance.Spec.AllowAutoCreate {
		r.recorder.Event(r.instance, "Warning", opensearchAPIUpdated, "OpenSearch Component Index template does not support allow_auto_create")
	}

	r.cluster, err = util.FetchOpensearchCluster(r.client, r.ctx, types.NamespacedName{
		Name:      r.instance.Spec.OpensearchRef.Name,
		Namespace: r.instance.Namespace,
	})
	if err != nil {
		reason = "error fetching opensearch cluster"
		r.logger.Error(err, "failed to fetch opensearch cluster")
		r.recorder.Event(r.instance, "Warning", opensearchError, reason)
		return
	}

	if r.cluster == nil {
		r.logger.Info("opensearch cluster does not exist, requeueing")
		reason = "waiting for opensearch cluster to exist"
		r.recorder.Event(r.instance, "Normal", opensearchPending, reason)
		result = ctrl.Result{
			Requeue:      true,
			RequeueAfter: 10 * time.Second,
		}
		return
	}

	// Check cluster ref has not changed
	if r.instance.Status.ManagedCluster != nil {
		if *r.instance.Status.ManagedCluster != r.cluster.UID {
			reason = "cannot change the cluster a component template refers to"
			err = fmt.Errorf("%s", reason)
			r.recorder.Event(r.instance, "Warning", opensearchRefMismatch, reason)
			return
		}
	} else {
		if ptr.Deref(r.updateStatus, true) {
			err = r.client.UdateObjectStatus(r.instance, func(object client.Object) {
				instance := object.(*opensearchv1.OpensearchComponentTemplate)
				instance.Status.ManagedCluster = &r.cluster.UID
			})
			if err != nil {
				reason = fmt.Sprintf("failed to update status: %s", err)
				r.recorder.Event(r.instance, "Warning", statusError, reason)
				return
			}
		}
	}

	// Check cluster is ready. A stopped cluster keeps its phase, so check the stop too.
	if r.cluster.Status.Phase != opensearchv1.PhaseRunning || helpers.IsStopInEffect(r.cluster) {
		r.logger.Info("opensearch cluster is not running, requeueing")
		reason = "waiting for opensearch cluster status to be running"
		r.recorder.Event(r.instance, "Normal", opensearchPending, reason)
		result = ctrl.Result{
			Requeue:      true,
			RequeueAfter: 10 * time.Second,
		}
		return
	}

	r.osClient, err = util.CreateClientForCluster(r.client, r.ctx, r.cluster, r.osClientTransport)
	if err != nil {
		reason = "error creating opensearch client"
		r.recorder.Event(r.instance, "Warning", opensearchError, reason)
		return
	}

	templateName := r.instance.Name
	if r.instance.Spec.Name != "" {
		templateName = r.instance.Spec.Name
	}

	// Check component template state to make sure we don't touch preexisting component templates
	if r.instance.Status.ExistingComponentTemplate == nil {
		var exists bool
		exists, err = services.ComponentTemplateExists(r.ctx, r.osClient, templateName)
		if err != nil {
			reason = "failed to get component template status from OpenSearch API"
			r.logger.Error(err, reason)
			r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
			return
		}
		if ptr.Deref(r.updateStatus, true) {
			err = r.client.UdateObjectStatus(r.instance, func(object client.Object) {
				instance := object.(*opensearchv1.OpensearchComponentTemplate)
				// A concurrent writer (e.g. the migration controller restoring
				// the migrated status) may have set this already; don't clobber it.
				if instance.Status.ExistingComponentTemplate == nil {
					instance.Status.ExistingComponentTemplate = &exists
				}
			})
			if err != nil {
				reason = fmt.Sprintf("failed to update status: %s", err)
				r.recorder.Event(r.instance, "Warning", statusError, reason)
				return
			}
		} else {
			// Emit an event for unit testing assertion
			r.recorder.Event(r.instance, "Normal", "UnitTest", fmt.Sprintf("exists is %t", exists))
			return
		}
	}

	// If component template is existing do nothing
	if *r.instance.Status.ExistingComponentTemplate {
		reason = opensearchComponentTemplateExists
		return
	}

	// the template name is immutable, so check the old name (r.instance.Status.ComponentTemplateName) against the new
	if r.instance.Status.ComponentTemplateName != "" && templateName != r.instance.Status.ComponentTemplateName {
		reason = "cannot change the component template name"
		err = fmt.Errorf("%s", reason)
		r.recorder.Event(r.instance, "Warning", opensearchComponentTemplateNameMismatch, reason)
		return
	}

	// rewrite the CRD format to the gateway format
	resource := helpers.TranslateComponentTemplateToRequest(r.instance.Spec)

	shouldUpdate, err := services.ShouldUpdateComponentTemplate(r.ctx, r.osClient, templateName, resource)
	if err != nil {
		reason = "failed to get component template status from OpenSearch API"
		r.logger.Error(err, reason)
		r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
		return
	}

	if !shouldUpdate {
		r.logger.V(1).Info(fmt.Sprintf("component template %s is in sync", r.instance.Name))
		result = ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}
		return
	}

	err = services.CreateOrUpdateComponentTemplate(r.ctx, r.osClient, templateName, resource)
	if err != nil {
		reason = "failed to update component template with OpenSearch API"
		r.logger.Error(err, reason)
		r.recorder.Event(r.instance, "Warning", opensearchAPIError, reason)
	}

	r.recorder.Event(r.instance, "Normal", opensearchAPIUpdated, "component template updated in opensearch")

	result = ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}
	return
}

func (r *ComponentTemplateReconciler) Delete() error {
	// If we have never successfully reconciled we can just exit
	if r.instance.Status.ExistingComponentTemplate == nil {
		return nil
	}

	if *r.instance.Status.ExistingComponentTemplate {
		r.logger.Info("component template was pre-existing; not deleting")
		return nil
	}

	var err error

	r.cluster, err = util.FetchOpensearchCluster(r.client, r.ctx, types.NamespacedName{
		Name:      r.instance.Spec.OpensearchRef.Name,
		Namespace: r.instance.Namespace,
	})
	if err != nil {
		return err
	}

	if r.cluster == nil || !r.cluster.DeletionTimestamp.IsZero() {
		// If the opensearch cluster doesn't exist, we don't need to delete anything
		return nil
	}

	r.osClient, err = util.CreateClientForCluster(r.client, r.ctx, r.cluster, r.osClientTransport)
	if err != nil {
		return err
	}

	templateName := r.instance.Name
	if r.instance.Spec.Name != "" {
		templateName = r.instance.Spec.Name
	}

	exist, err := services.ComponentTemplateExists(r.ctx, r.osClient, templateName)
	if err != nil {
		return err
	}
	if !exist {
		r.logger.V(1).Info("component template already deleted from opensearch")
		return nil
	}

	return services.DeleteComponentTemplate(r.ctx, r.osClient, templateName)
}
