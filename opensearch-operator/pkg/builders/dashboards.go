package builders

import (
	"fmt"
	"sort"
	"strings"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

/// Package that declare and build all the resources that related to the OpenSearch-Dashboard ///

func NewDashboardsDeploymentForCR(cr *opensearchv1.OpenSearchCluster, volumes []corev1.Volume, volumeMounts []corev1.VolumeMount, annotations map[string]string) *appsv1.Deployment {
	var replicas = ptr.Deref(cr.Spec.Dashboards.Replicas, 1)
	if helpers.IsClusterStopped(cr) {
		replicas = 0
	}
	var port int32 = 5601
	var mode int32 = 420
	resources := cr.Spec.Dashboards.Resources

	image := helpers.ResolveDashboardsImage(cr)

	volumes = append(volumes, corev1.Volume{
		Name: "dashboards-config",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				DefaultMode:          &mode,
				LocalObjectReference: corev1.LocalObjectReference{Name: fmt.Sprintf("%s-dashboards-config", cr.Name)},
			},
		},
	})
	dashboardsHome := cr.Spec.Dashboards.GetOpenSearchDashboardsHome()
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "dashboards-config",
		MountPath: dashboardsHome + "/config/opensearch_dashboards.yml",
		SubPath:   "opensearch_dashboards.yml",
	})

	podSecurityContext := cr.Spec.Dashboards.PodSecurityContext
	securityContext := cr.Spec.Dashboards.SecurityContext

	env := []corev1.EnvVar{
		{
			Name:  "OPENSEARCH_HOSTS",
			Value: URLForCluster(cr),
		},
		{
			Name:  "SERVER_HOST",
			Value: "0.0.0.0",
		},
	}

	// The Dashboards image only removes its security plugin when this is set.
	// It must be paired with the OpenSearch DISABLE_SECURITY_PLUGIN variables,
	// which are applied whenever the cluster has no TLS. A later Dashboards env
	// entry with the same name overrides this.
	if !helpers.IsSecurityPluginEnabled(cr) {
		env = append(env, corev1.EnvVar{
			Name:  "DISABLE_SECURITY_DASHBOARDS_PLUGIN",
			Value: "true",
		})
	}

	if len(cr.Spec.Dashboards.Env) != 0 {
		env = append(env, cr.Spec.Dashboards.Env...)
	}

	var secretRef corev1.LocalObjectReference
	if cr.Spec.Dashboards.OpensearchCredentialsSecret.Name != "" {
		// Custom credentials supplied
		secretRef = cr.Spec.Dashboards.OpensearchCredentialsSecret
	} else {
		// Use generated Dashboards password secret (always available, regardless of security settings)
		generatedSecretName := helpers.GeneratedDashboardsCredentialsSecretName(cr)
		secretRef = corev1.LocalObjectReference{Name: generatedSecretName}
	}
	env = append(env, corev1.EnvVar{Name: "OPENSEARCH_USERNAME", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: secretRef, Key: "username"}}})
	env = append(env, corev1.EnvVar{Name: "OPENSEARCH_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: secretRef, Key: "password"}}})

	// The selector is immutable, so it only holds operator-owned labels
	selectorLabels := map[string]string{
		"opensearch.cluster.dashboards": cr.Name,
	}
	labels := map[string]string{}
	for key, value := range selectorLabels {
		labels[key] = value
	}

	// cr.Spec.Dashboards.labels; selector labels can't be overridden or the pods stop matching the selector
	for key, value := range cr.Spec.Dashboards.Labels {
		if _, reserved := selectorLabels[key]; reserved {
			continue
		}
		labels[key] = value
	}

	// If annotations are not provided as a func parameter, such as during automated testing
	if annotations == nil {
		annotations = make(map[string]string)
	}

	// cr.Spec.Dashboards.annotations
	for annotationsKey, annotationsVal := range cr.Spec.Dashboards.Annotations {
		annotations[annotationsKey] = annotationsVal
	}

	var probeScheme corev1.URIScheme = "HTTP"
	if cr.Spec.Dashboards.Tls != nil && cr.Spec.Dashboards.Tls.Enable {
		probeScheme = "HTTPS"
	}

	healthcheckPath := "/api/reporting/stats"

	// Figure out if the opensearch cluster runs with a base path configured
	if cr.Spec.Dashboards.BasePath != "" {
		// If basePath is correctly setup, prefix healthcheck path
		healthcheckPath = fmt.Sprintf("%s%s", cr.Spec.Dashboards.BasePath, healthcheckPath)
	}

	probe := corev1.Probe{
		PeriodSeconds:       20,
		TimeoutSeconds:      5,
		FailureThreshold:    10,
		SuccessThreshold:    1,
		InitialDelaySeconds: 10,

		/// changed from /api/status to /api/reporting/stats
		// to use /api/status add
		/*httpHeaders:
		  - name: Authorization
		    value: Basic YWRtaW46YWRtaW4=*/

		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   healthcheckPath,
				Port:   intstr.IntOrString{IntVal: port},
				Scheme: probeScheme,
			},
		},
	}

	// Dashboards only listens once its saved-objects migration is done, and killing it
	// mid-migration leaves .kibana_1 stuck, so first boot gets about 20 minutes.
	startupProbe := probe
	startupProbe.FailureThreshold = 60

	var startupConfig, livenessConfig, readinessConfig *opensearchv1.ProbeConfig
	if probes := cr.Spec.Dashboards.Probes; probes != nil {
		startupConfig, livenessConfig, readinessConfig = probes.Startup, probes.Liveness, probes.Readiness
	}

	mainCommand := helpers.BuildMainCommandOSD("./bin/opensearch-dashboards-plugin", cr.Spec.Dashboards.PluginsList, "./opensearch-dashboards-docker-entrypoint.sh")

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Name + "-dashboards",
			Namespace:   cr.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels,
			},
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				// Match the API server defaults explicitly; leaving rollingUpdate unset
				// makes the three-way patch non-empty on every reconcile.
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       ptr.To(intstr.FromString("25%")),
					MaxUnavailable: ptr.To(intstr.FromString("25%")),
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{
					Volumes: volumes,
					Containers: []corev1.Container{
						{
							Name:            "dashboards",
							Image:           image.GetImage(),
							ImagePullPolicy: image.GetImagePullPolicy(),
							Resources:       resources,
							Ports: []corev1.ContainerPort{
								{
									Name:          "http",
									ContainerPort: port,
								},
							},
							StartupProbe:    withProbeConfig(startupProbe, startupConfig),
							LivenessProbe:   withProbeConfig(probe, livenessConfig),
							ReadinessProbe:  withProbeConfig(probe, readinessConfig),
							Env:             env,
							VolumeMounts:    volumeMounts,
							Command:         mainCommand,
							SecurityContext: securityContext,
						},
					},
					ServiceAccountName:        cr.Spec.General.ServiceAccount,
					ImagePullSecrets:          image.ImagePullSecrets,
					NodeSelector:              cr.Spec.Dashboards.NodeSelector,
					Tolerations:               cr.Spec.Dashboards.Tolerations,
					Affinity:                  getAffinity(cr.Spec.Dashboards.Affinity, cr.Name),
					SecurityContext:           podSecurityContext,
					HostAliases:               cr.Spec.Dashboards.HostAliases,
					TopologySpreadConstraints: cr.Spec.Dashboards.TopologySpreadConstraints,
					PriorityClassName:         cr.Spec.Dashboards.PriorityClassName,
					HostNetwork:               cr.Spec.General.HostNetwork,
				},
			},
		},
	}
}

// withProbeConfig returns a copy of probe with every timing field set above zero in config applied.
func withProbeConfig(probe corev1.Probe, config *opensearchv1.ProbeConfig) *corev1.Probe {
	result := probe.DeepCopy()
	if config == nil {
		return result
	}
	if config.InitialDelaySeconds > 0 {
		result.InitialDelaySeconds = config.InitialDelaySeconds
	}
	if config.PeriodSeconds > 0 {
		result.PeriodSeconds = config.PeriodSeconds
	}
	if config.TimeoutSeconds > 0 {
		result.TimeoutSeconds = config.TimeoutSeconds
	}
	if config.SuccessThreshold > 0 {
		result.SuccessThreshold = config.SuccessThreshold
	}
	if config.FailureThreshold > 0 {
		result.FailureThreshold = config.FailureThreshold
	}
	return result
}

func NewDashboardsConfigMapForCR(cr *opensearchv1.OpenSearchCluster, name string, config map[string]string) *corev1.ConfigMap {
	config["server.name"] = cr.Name + "-dashboards"

	// Don't override verificationMode
	if _, ok := config["opensearch.ssl.verificationMode"]; !ok {
		config["opensearch.ssl.verificationMode"] = "none"
	}

	if cr.Spec.Dashboards.BasePath != "" {
		config["server.basePath"] = cr.Spec.Dashboards.BasePath
		config["server.rewriteBasePath"] = "true"
	}

	keys := make([]string, 0, len(config))

	for key := range config {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var sb strings.Builder
	for _, key := range keys {
		fmt.Fprintf(&sb, "%s: %s\n", key, config[key])
	}
	data := sb.String()

	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cr.Namespace,
		},
		Data: map[string]string{
			helpers.DashboardConfigName: data,
		},
	}
}

func NewDashboardsSvcForCr(cr *opensearchv1.OpenSearchCluster, customLabels map[string]string) *corev1.Service {
	var port int32 = 5601

	metadataLabels := map[string]string{
		"opensearch.cluster.dashboards": cr.Name,
	}
	selectorLabels := map[string]string{
		"opensearch.cluster.dashboards": cr.Name,
	}

	// Merge customLabels into metadataLabels only
	for key, value := range customLabels {
		metadataLabels[key] = value
	}

	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Spec.General.ServiceName + "-dashboards",
			Namespace:   cr.Namespace,
			Labels:      metadataLabels,
			Annotations: cr.Spec.Dashboards.Annotations,
		},
		Spec: corev1.ServiceSpec{
			// Type does not need to be checked for a nil value as ClusterIP is set as the default in the CRD
			Type:                     cr.Spec.Dashboards.Service.Type,
			LoadBalancerSourceRanges: cr.Spec.Dashboards.Service.LoadBalancerSourceRanges,
			Ports: []corev1.ServicePort{
				{
					Name:     "http",
					Protocol: "TCP",
					Port:     port,
					TargetPort: intstr.IntOrString{
						IntVal: port,
					},
				},
			},
			Selector: selectorLabels,
		},
	}
}
