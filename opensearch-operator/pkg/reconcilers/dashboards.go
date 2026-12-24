package reconcilers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconciler"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/util"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const dashboardsReconcilerName = "dashboards"

type DashboardsReconciler struct {
	client            k8s.K8sClient
	recorder          record.EventRecorder
	reconcilerContext *ReconcilerContext
	instance          *opensearchv1.OpenSearchCluster
	logger            logr.Logger
	pki               tls.PKI
}

func NewDashboardsReconciler(
	client client.Client,
	ctx context.Context,
	recorder record.EventRecorder,
	reconcilerContext *ReconcilerContext,
	instance *opensearchv1.OpenSearchCluster,
	opts ...reconciler.ResourceReconcilerOption,
) *DashboardsReconciler {
	return &DashboardsReconciler{
		client:            k8s.NewK8sClient(client, ctx, append(opts, reconciler.WithLog(log.FromContext(ctx).WithValues("reconciler", dashboardsReconcilerName)))...),
		reconcilerContext: reconcilerContext,
		recorder:          recorder,
		instance:          instance,
		logger:            log.FromContext(ctx),
		pki:               tls.NewPKI(),
	}
}

func (r *DashboardsReconciler) Name() string { return dashboardsReconcilerName }

func (r *DashboardsReconciler) Reconcile() (ctrl.Result, error) {
	if !r.instance.Spec.Dashboards.Enable {
		return ctrl.Result{}, r.deleteDisabledResources()
	}
	result := reconciler.CombinedResult{}

	volumes, volumeMounts, tlsCertChecksum, err := r.handleTls()
	if err != nil {
		return ctrl.Result{}, err
	}

	// add any aditional dashboard config to the reconciler context
	for key, value := range r.instance.Spec.Dashboards.AdditionalConfig {
		r.reconcilerContext.AddDashboardsConfig(key, value)
	}

	// Generate additional volumes
	addVolumes, addVolumeMounts, _, err := util.CreateAdditionalVolumes(
		r.client,
		r.instance.Namespace,
		r.instance.Spec.Dashboards.AdditionalVolumes,
	)
	if err != nil {
		return ctrl.Result{}, err
	}

	volumes = append(volumes, addVolumes...)
	volumeMounts = append(volumeMounts, addVolumeMounts...)

	// Ensure Dashboards credentials secret exists (always generated/administered)
	// OpensearchCredentialsSecret is optional - check if Name is set
	if r.instance.Spec.Dashboards.OpensearchCredentialsSecret.Name == "" {
		dashboardsCredSecret, managedByOperator, err := helpers.EnsureDashboardsCredentialsSecret(r.client, r.instance)
		if err != nil {
			r.logger.Error(err, "Unable to ensure Dashboards credentials secret")
			return ctrl.Result{Requeue: true, RequeueAfter: time.Second * 30}, err
		}
		if managedByOperator && dashboardsCredSecret != nil {
			result.CombineErr(ctrl.SetControllerReference(r.instance, dashboardsCredSecret, r.client.Scheme()))
			result.Combine(r.client.ReconcileResource(dashboardsCredSecret, reconciler.StatePresent))
		}
	}

	cm := builders.NewDashboardsConfigMapForCR(r.instance, fmt.Sprintf("%s-dashboards-config", r.instance.Name), r.reconcilerContext.DashboardsConfig)
	result.CombineErr(ctrl.SetControllerReference(r.instance, cm, r.client.Scheme()))
	result.Combine(r.client.CreateConfigMap(cm))

	annotations := make(map[string]string)

	if cmData, ok := cm.Data[helpers.DashboardConfigName]; ok {
		sha1sum, err := util.GetSha1Sum([]byte(cmData))
		if err != nil {
			return ctrl.Result{}, err
		}

		annotations[helpers.DashboardChecksumName] = sha1sum
	}
	// Dashboards only reads its certificate at startup, so roll the pods on renewal
	if tlsCertChecksum != "" {
		annotations[helpers.DashboardTlsChecksumName] = tlsCertChecksum
	}

	deployment := builders.NewDashboardsDeploymentForCR(r.instance, volumes, volumeMounts, annotations)
	result.CombineErr(ctrl.SetControllerReference(r.instance, deployment, r.client.Scheme()))
	deleting, err := r.deleteDeploymentOnSelectorChange(deployment)
	if err != nil {
		result.CombineErr(err)
	} else if deleting {
		// The orphaning delete is async; create the new Deployment once the old one is gone
		result.Combine(&ctrl.Result{RequeueAfter: 5 * time.Second}, nil)
	} else {
		result.Combine(r.client.CreateDeployment(deployment))
	}

	svc := builders.NewDashboardsSvcForCr(r.instance, r.instance.Spec.Dashboards.Service.Labels)
	result.CombineErr(ctrl.SetControllerReference(r.instance, svc, r.client.Scheme()))
	result.Combine(r.client.CreateService(svc))

	return result.Result, result.Err
}

// deleteDisabledResources removes what the operator created for Dashboards once it is disabled.
// The generated <cluster>-dashboards-password Secret stays, as the security config is built from it
// whether or not Dashboards is enabled.
func (r *DashboardsReconciler) deleteDisabledResources() error {
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: r.instance.Namespace}
	}
	var errs []error
	for _, obj := range []client.Object{
		&appsv1.Deployment{ObjectMeta: meta(r.instance.Name + "-dashboards")},
		&corev1.Service{ObjectMeta: meta(r.instance.Spec.General.ServiceName + "-dashboards")},
		&corev1.ConfigMap{ObjectMeta: meta(r.instance.Name + "-dashboards-config")},
		&corev1.Secret{ObjectMeta: meta(r.instance.Name + "-dashboards-cert")},
	} {
		if err := r.client.DeleteIfControlledBy(obj, r.instance); err != nil {
			errs = append(errs, fmt.Errorf("failed to delete dashboards %T %s: %w", obj, obj.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

// deleteDeploymentOnSelectorChange deletes the existing Deployment, orphaning its ReplicaSets and
// pods, when its selector differs from the desired one, and reports whether the old Deployment is
// still being deleted. The selector is immutable, and Deployments created before it was narrowed
// to operator-owned labels still carry the user labels. The recreated Deployment adopts the
// orphaned ReplicaSets, whose labels match the new selector.
func (r *DashboardsReconciler) deleteDeploymentOnSelectorChange(desired *appsv1.Deployment) (bool, error) {
	existing, err := r.client.GetDeployment(desired.Name, desired.Namespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if existing.DeletionTimestamp != nil {
		return true, nil
	}
	// The selector is fully operator-owned; anything that adds selector labels would cause a recreate on every pass
	var existingSelector map[string]string
	if existing.Spec.Selector != nil {
		existingSelector = existing.Spec.Selector.MatchLabels
	}
	if reflect.DeepEqual(existingSelector, desired.Spec.Selector.MatchLabels) {
		return false, nil
	}
	r.logger.Info(fmt.Sprintf("Deployment selector changed, recreating Deployment %s/%s", existing.Namespace, existing.Name))
	if err := r.client.DeleteDeployment(&existing, true); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	r.recorder.AnnotatedEventf(r.instance, map[string]string{"cluster-name": r.instance.GetName()}, "Warning", "DeploymentRecreated",
		"Deployment %s/%s is being recreated because its selector changed; existing pods keep serving and will be adopted by the new Deployment", existing.Namespace, existing.Name)
	return true, nil
}

func (r *DashboardsReconciler) handleTls() ([]corev1.Volume, []corev1.VolumeMount, string, error) {
	if r.instance.Spec.Dashboards.Tls == nil || !r.instance.Spec.Dashboards.Tls.Enable {
		return nil, nil, "", nil
	}
	clusterName := r.instance.Name
	namespace := r.instance.Namespace
	annotations := map[string]string{"cluster-name": r.instance.GetName()}
	tlsSecretName := clusterName + "-dashboards-cert"
	tlsConfig := r.instance.Spec.Dashboards.Tls
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount
	var tlsCertChecksum string

	if tlsConfig.Generate {
		r.logger.Info("Generating certificates")
		r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Security", "Starting to generating certificates for Dashboard Cluster")
		// Take CA from TLS reconciler or generate new one
		var ca tls.Cert
		var err error
		if tlsConfig.CaSecret.Name != "" {
			ca, err = r.providedCaCert(tlsConfig.CaSecret.Name, namespace)
		} else {
			ca, err = util.ReadOrGenerateCaCert(r.pki, r.client, r.instance)
		}
		if err != nil {
			return volumes, volumeMounts, "", err
		}

		// Generate cert and create secret, or renew the existing one
		tlsSecret, err := r.client.GetSecret(tlsSecretName, namespace)
		exists := err == nil
		var renewReason string
		if exists {
			renewReason, _, _ = certRenewalReason(tlsSecret.Data[corev1.TLSCertKey], ca, tlsConfig.RotateDaysBeforeExpiry)
			if renewReason != "" {
				r.logger.Info("Renewing dashboards certificate", "reason", renewReason)
			}
		}
		if !exists || renewReason != "" {
			// Generate tls cert and put it into secret
			dnsNames := []string{
				fmt.Sprintf("%s-dashboards", clusterName),
				fmt.Sprintf("%s-dashboards.%s", clusterName, namespace),
				fmt.Sprintf("%s-dashboards.%s.svc", clusterName, namespace),
				fmt.Sprintf("%s-dashboards.%s.svc.%s", clusterName, namespace, helpers.ClusterDnsBase()),
			}
			validity := 365 * 24 * time.Hour
			if tlsConfig.Duration != nil {
				validity = tlsConfig.Duration.Duration
			}
			nodeCert, err := ca.CreateAndSignCertificate(clusterName+"-dashboards", clusterName, dnsNames, validity)
			if err != nil {
				r.logger.Error(err, "Failed to create tls certificate")
				r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Security", "Failed to store tls certificate for Dashboard Cluster")
				return volumes, volumeMounts, "", err
			}
			if exists {
				tlsSecret.Data = nodeCert.SecretData(ca)
				err = r.client.UpdateSecret(&tlsSecret)
			} else {
				tlsSecret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tlsSecretName, Namespace: namespace}, Data: nodeCert.SecretData(ca)}
				if err := ctrl.SetControllerReference(r.instance, &tlsSecret, r.client.Scheme()); err != nil {
					return nil, nil, "", err
				}
				_, err = r.client.CreateSecret(&tlsSecret)
			}
			if err != nil {
				r.logger.Error(err, "Failed to store tls certificate in secret")
				r.recorder.AnnotatedEventf(r.instance, annotations, "Warning", "Security", "Failed to store tls certificate for Dashboard Cluster")
				return volumes, volumeMounts, "", err
			}
		}
		if tlsCertChecksum, err = util.GetSha1Sum(tlsSecret.Data[corev1.TLSCertKey]); err != nil {
			return nil, nil, "", err
		}
		// Mount secret
		volume := corev1.Volume{Name: "tls-cert", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: tlsSecretName}}}
		volumes = append(volumes, volume)
		dashboardsHome := r.instance.Spec.Dashboards.GetOpenSearchDashboardsHome()
		mount := corev1.VolumeMount{Name: "tls-cert", MountPath: dashboardsHome + "/certs"}
		volumeMounts = append(volumeMounts, mount)
	} else {
		r.recorder.AnnotatedEventf(r.instance, annotations, "Normal", "Security", "Notice - using externally provided certificates for Dashboard Cluster")
		volume := corev1.Volume{Name: "tls-cert", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: tlsConfig.Secret.Name}}}
		volumes = append(volumes, volume)
		dashboardsHome := r.instance.Spec.Dashboards.GetOpenSearchDashboardsHome()
		mount := corev1.VolumeMount{Name: "tls-cert", MountPath: dashboardsHome + "/certs"}
		volumeMounts = append(volumeMounts, mount)
	}
	dashboardsHome := r.instance.Spec.Dashboards.GetOpenSearchDashboardsHome()
	r.reconcilerContext.AddDashboardsConfig("server.ssl.enabled", "true")
	r.reconcilerContext.AddDashboardsConfig("server.ssl.key", dashboardsHome+"/certs/tls.key")
	r.reconcilerContext.AddDashboardsConfig("server.ssl.certificate", dashboardsHome+"/certs/tls.crt")
	return volumes, volumeMounts, tlsCertChecksum, nil
}

func (r *DashboardsReconciler) providedCaCert(secretName string, namespace string) (tls.Cert, error) {
	var ca tls.Cert
	caSecret, err := r.client.GetSecret(secretName, namespace)
	if err != nil {
		return ca, err
	}
	ca = r.pki.CAFromSecret(caSecret.Data)
	return ca, nil
}

func (r *DashboardsReconciler) DeleteResources() (ctrl.Result, error) {
	result := reconciler.CombinedResult{}
	return result.Result, result.Err
}
