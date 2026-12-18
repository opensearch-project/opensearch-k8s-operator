package builders

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"k8s.io/utils/ptr"

	monitoring "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

/// package that declare and build all the resources that related to the OpenSearch cluster ///

var (
	DefaultDiskSize = resource.MustParse("30Gi")
)

const (
	ConfigurationChecksumAnnotation  = "opensearch.org/config"
	defaultMonitoringPlugin          = "https://github.com/opensearch-project/opensearch-prometheus-exporter/releases/download/%s.0/prometheus-exporter-%s.0.zip"
	securityconfigChecksumAnnotation = "securityconfig/checksum"
	// securityconfigUserChecksumAnnotation stores a checksum of only the user-provided
	// securityConfigSecret (pre-merge with the operator's embedded defaults and managed user
	// hashes). It is what operator <=2.8.0 wrote as securityconfigChecksumAnnotation, so it lets
	// a job created by that job comparison logic recognize a job left behind by an older operator
	// during CR adoption/migration without treating the hashing-scheme change itself as a config
	// change that must be re-applied.
	securityconfigUserChecksumAnnotation = "securityconfig/user-checksum"

	nodeAttributesVolumeName = "node-attributes"
	nodeAttributesFileName   = "attributes.env"

	metricsPort             int32 = 9600
	rcaPort                 int32 = 9650
	dashboardsSelectorLabel       = "opensearch.cluster.dashboards"

	// NodeAttributesClusterRoleName is the name of the shared, install-time
	// ClusterRole that grants "get" on nodes. The operator is allowed to bind
	// only this role to per-cluster ServiceAccounts, so it never needs broad
	// node read access, ClusterRole creation rights, or the "escalate" verb.
	NodeAttributesClusterRoleName = "opensearch-node-attributes"
)

// nodeAttributesEnabled reports whether the cluster maps any Kubernetes node
// labels onto OpenSearch node attributes.
func nodeAttributesEnabled(cr *opensearchv1.OpenSearchCluster) bool {
	return len(cr.Spec.General.NodeAttributes) > 0
}

// securityDisabledEnv turns the security plugin off through the image entrypoint
// when no TLS is configured, so the demo installer does not enable HTTPS.
// OpenSearch before 2.12 checks the two variables separately, so both are set.
// The entrypoint ignores both when the plugin is not installed. Writing
// plugins.security.disabled into opensearch.yml would fail startup on those
// images, and the entrypoint's -E flag overrides opensearch.yml when the plugin
// is installed. Env appended by the caller overrides these values.
func securityDisabledEnv(cr *opensearchv1.OpenSearchCluster) []corev1.EnvVar {
	if helpers.IsSecurityPluginEnabled(cr) {
		return nil
	}
	return []corev1.EnvVar{
		{Name: "DISABLE_INSTALL_DEMO_CONFIG", Value: "true"},
		{Name: "DISABLE_SECURITY_PLUGIN", Value: "true"},
	}
}

// NodeAttributesServiceAccountName returns the name of the managed ServiceAccount
// created by the operator when nodeAttributes are enabled.
func NodeAttributesServiceAccountName(cr *opensearchv1.OpenSearchCluster) string {
	return cr.Name + "-node-attributes"
}

// NodeAttributesClusterRoleBindingName returns the name of the per-cluster
// ClusterRoleBinding created by the operator. The namespace is embedded to avoid
// collisions across namespaces since ClusterRoleBindings are cluster-scoped.
func NodeAttributesClusterRoleBindingName(cr *opensearchv1.OpenSearchCluster) string {
	return cr.Name + "-" + cr.Namespace + "-node-attributes"
}

// NodeAttributesManagedServiceAccount builds the ServiceAccount owned by the cluster.
func NodeAttributesManagedServiceAccount(cr *opensearchv1.OpenSearchCluster) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      NodeAttributesServiceAccountName(cr),
			Namespace: cr.Namespace,
			Labels:    map[string]string{helpers.ClusterLabel: cr.Name},
		},
	}
}

// NodeAttributesClusterRoleBinding binds the shared node-attributes ClusterRole
// to the managed ServiceAccount. The ClusterRole itself is shipped by the Helm
// chart, and the operator is granted a narrow "bind" permission for that role.
func NodeAttributesClusterRoleBinding(cr *opensearchv1.OpenSearchCluster) *rbacv1.ClusterRoleBinding {
	return NodeAttributesClusterRoleBindingWithRoleName(cr, NodeAttributesClusterRoleName)
}

// NodeAttributesClusterRoleBindingWithRoleName binds the configured shared
// node-attributes ClusterRole to the managed ServiceAccount.
func NodeAttributesClusterRoleBindingWithRoleName(cr *opensearchv1.OpenSearchCluster, roleName string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   NodeAttributesClusterRoleBindingName(cr),
			Labels: map[string]string{helpers.ClusterLabel: cr.Name},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     roleName,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      NodeAttributesServiceAccountName(cr),
				Namespace: cr.Namespace,
			},
		},
	}
}

// NodeAttributesEffectiveServiceAccount returns the service account name to set
// on OpenSearch pods when nodeAttributes are enabled. If the user has explicitly
// configured one in spec.general.serviceAccount, that takes precedence.
func NodeAttributesEffectiveServiceAccount(cr *opensearchv1.OpenSearchCluster) string {
	if cr.Spec.General.ServiceAccount != "" {
		return cr.Spec.General.ServiceAccount
	}
	return NodeAttributesServiceAccountName(cr)
}

// nodeAttributesDir is the directory in the OpenSearch config folder where the
// resolved node attributes file is shared between the init and main containers.
func nodeAttributesDir(cr *opensearchv1.OpenSearchCluster) string {
	return cr.Spec.General.GetOpenSearchHome() + "/config/node-attributes"
}

// nodeAttributesVolume is the emptyDir shared between the node-attributes init
// container (writer) and the OpenSearch container (reader).
func nodeAttributesVolume() corev1.Volume {
	return corev1.Volume{
		Name:         nodeAttributesVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
}

func nodeAttributesVolumeMount(cr *opensearchv1.OpenSearchCluster) corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      nodeAttributesVolumeName,
		MountPath: nodeAttributesDir(cr),
	}
}

// nodeAttributesEntrypoint wraps the OpenSearch entrypoint so that the resolved
// attributes file is sourced first, exporting the node.attr.* placeholders that
// opensearch.yml references before the JVM starts.
func nodeAttributesEntrypoint(cr *opensearchv1.OpenSearchCluster, entrypoint string) string {
	return fmt.Sprintf(". %s/%s && %s", nodeAttributesDir(cr), nodeAttributesFileName, entrypoint)
}

const nodeAttributesInitScriptTemplate = `#!/usr/bin/env bash
set -euo pipefail

attrs_file=__ATTRS_FILE__
sa=/var/run/secrets/kubernetes.io/serviceaccount
node_json="$(curl -sS --fail --connect-timeout 5 --max-time 10 --retry 5 --retry-delay 1 --retry-all-errors --cacert "$sa/ca.crt" -H "Authorization: Bearer $(cat "$sa/token")" "https://kubernetes.default.svc/api/v1/nodes/$NODE_NAME")"

read_label() {
  local key="$1" line
  while IFS= read -r line; do
    line="${line#"${line%%[![:space:]]*}"}"
    if [[ "$line" == "\"$key\":"* ]]; then
      line="${line#*:}"
      line="${line#"${line%%[![:space:]]*}"}"
      line="${line#\"}"
      line="${line%\"}"
      printf '%s' "$line"
      return 0
    fi
  done < <(printf '%s' "$node_json" | tr ',{}' '\n')
}

: > "$attrs_file"
__ASSIGNMENTS__`

func nodeAttributeAssignmentScript(attr opensearchv1.NodeAttribute) string {
	envVar := helpers.NodeAttributeEnvVar(attr.Name)
	return fmt.Sprintf(
		"value=\"$(read_label %q)\"\n"+
			"printf 'node-attributes: node.attr.%s from node label %s -> %s=%%s\\n' \"$value\"\n"+
			"printf 'export %s=%%q\\n' \"$value\" >> \"$attrs_file\"\n",
		attr.NodeLabel,
		attr.Name,
		attr.NodeLabel,
		envVar,
		envVar,
	)
}

func nodeAttributesInitScript(cr *opensearchv1.OpenSearchCluster) string {
	var assignments strings.Builder
	for _, attr := range cr.Spec.General.NodeAttributes {
		assignments.WriteString(nodeAttributeAssignmentScript(attr))
	}
	return strings.NewReplacer(
		"__ATTRS_FILE__", fmt.Sprintf("%q", nodeAttributesDir(cr)+"/"+nodeAttributesFileName),
		"__ASSIGNMENTS__", assignments.String(),
	).Replace(nodeAttributesInitScriptTemplate)
}

// nodeAttributesInitContainer builds an init container that queries the
// Kubernetes API for the node hosting the pod and writes the configured labels
// as exported, shell-quoted environment variables to the shared volume. The
// OpenSearch image is used because it ships with bash and curl; the in-cluster
// ServiceAccount credentials are mounted automatically by Kubernetes.
func nodeAttributesInitContainer(
	cr *opensearchv1.OpenSearchCluster,
	image opensearchv1.ImageSpec,
	resources corev1.ResourceRequirements,
) corev1.Container {
	return corev1.Container{
		Name:            nodeAttributesVolumeName,
		Image:           image.GetImage(),
		ImagePullPolicy: image.GetImagePullPolicy(),
		Resources:       resources,
		Command:         []string{"/bin/bash", "-c", nodeAttributesInitScript(cr)},
		Env: []corev1.EnvVar{
			{
				Name:      "NODE_NAME",
				ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "spec.nodeName"}},
			},
		},
		VolumeMounts:    []corev1.VolumeMount{nodeAttributesVolumeMount(cr)},
		SecurityContext: cr.Spec.General.SecurityContext,
	}
}

// GetDefaultAffinity returns default pod anti-affinity that prefers to avoid
// co-locating pods from the same cluster on a single node.
func GetDefaultAffinity(clusterName string) *corev1.Affinity {
	return &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
				{
					Weight: 100,
					PodAffinityTerm: corev1.PodAffinityTerm{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								helpers.ClusterLabel: clusterName,
							},
						},
						TopologyKey: "kubernetes.io/hostname",
					},
				},
			},
		},
	}
}

// getAffinity returns the provided affinity if set, otherwise returns default affinity
func getAffinity(affinity *corev1.Affinity, clusterName string) *corev1.Affinity {
	if affinity != nil {
		return affinity
	}
	return GetDefaultAffinity(clusterName)
}

// probeClientCertSecret returns the operatorClientCert secret the default probes
// authenticate with, so they keep working with basic auth disabled. Empty means
// basic auth. Client certs need HTTPS, so plain HTTP keeps basic auth.
func probeClientCertSecret(cr *opensearchv1.OpenSearchCluster) string {
	if !helpers.IsHttpTlsEnabled(cr) ||
		cr.Spec.Security == nil ||
		cr.Spec.Security.Config == nil ||
		cr.Spec.Security.Config.OperatorClientCert.Name == "" {
		return ""
	}
	return cr.Spec.Security.Config.OperatorClientCert.Name
}

func NewSTSForNodePool(
	username string,
	cr *opensearchv1.OpenSearchCluster,
	node opensearchv1.NodePool,
	configChecksum string,
	volumes []corev1.Volume,
	volumeMounts []corev1.VolumeMount,
) *appsv1.StatefulSet {
	// To make sure disksize is not passed as empty
	var disksize resource.Quantity
	if node.DiskSize.IsZero() {
		disksize = DefaultDiskSize
	} else {
		disksize = node.DiskSize
	}

	var selectedRoles []string
	for _, role := range node.Roles {
		if helpers.ContainsString(helpers.ValidNodeRoles, role) {
			role = helpers.MapClusterRole(role, cr.Spec.General.Version)
			selectedRoles = append(selectedRoles, role)
		}
	}

	pvc := corev1.PersistentVolumeClaim{}
	dataVolume := corev1.Volume{}

	if node.Persistence == nil || node.Persistence.PVC != nil {
		mode := corev1.PersistentVolumeFilesystem
		pvc = corev1.PersistentVolumeClaim{
			ObjectMeta: func() metav1.ObjectMeta {
				if node.Persistence == nil {
					return metav1.ObjectMeta{
						Name: "data",
					}
				}
				return metav1.ObjectMeta{
					Name:        "data",
					Annotations: node.Persistence.PVC.Annotations,
					Labels:      node.Persistence.PVC.Labels,
				}
			}(),
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: func() []corev1.PersistentVolumeAccessMode {
					if node.Persistence == nil {
						return []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
					}
					return node.Persistence.PVC.AccessModes
				}(),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: disksize,
					},
				},
				StorageClassName: func() *string {
					if node.Persistence == nil {
						return nil
					}
					return node.Persistence.PVC.StorageClassName
				}(),
				VolumeMode: &mode,
			},
		}
	}

	if node.Persistence != nil {
		dataVolume.Name = "data"

		if node.Persistence.HostPath != nil {
			dataVolume.VolumeSource = corev1.VolumeSource{
				HostPath: node.Persistence.HostPath,
			}
			volumes = append(volumes, dataVolume)
		}

		if node.Persistence.EmptyDir != nil {
			dataVolume.VolumeSource = corev1.VolumeSource{
				EmptyDir: node.Persistence.EmptyDir,
			}
			volumes = append(volumes, dataVolume)
		}
	}

	opensearchHome := cr.Spec.General.GetOpenSearchHome()
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "data",
		MountPath: opensearchHome + "/data",
	})

	labels := map[string]string{
		helpers.ClusterLabel:  cr.Name,
		helpers.NodePoolLabel: node.Component,
	}
	annotations := map[string]string{
		ConfigurationChecksumAnnotation: configChecksum,
	}
	matchLabels := map[string]string{
		helpers.ClusterLabel:  cr.Name,
		helpers.NodePoolLabel: node.Component,
	}

	if helpers.ContainsString(selectedRoles, "master") {
		labels["opensearch.role"] = "master"
	}

	if helpers.ContainsString(selectedRoles, "cluster_manager") {
		labels["opensearch.role"] = "cluster_manager"
	}

	// cr.Spec.NodePool.labels
	for k, v := range node.Labels {
		labels[k] = v
	}

	// cr.Spec.NodePool.annotations
	for ak, vk := range node.Annotations {
		annotations[ak] = vk
	}

	runas := int64(0)

	if cr.Spec.General.Vendor == "Op" || cr.Spec.General.Vendor == "OP" ||
		cr.Spec.General.Vendor == "Opensearch" ||
		cr.Spec.General.Vendor == "opensearch" ||
		cr.Spec.General.Vendor == "os" ||
		cr.Spec.General.Vendor == "" {
		//	vendor = "opensearchproject/opensearch"
	} else {
		panic("vendor=elasticsearch not implemented")
		// vendor ="elasticsearch"
	}

	jvmHeapSizeSettings := helpers.CalculateJvmHeapSizeSettings(node.Resources.Requests.Memory())
	jvm := helpers.AppendJvmHeapSizeSettings(node.Jvm, jvmHeapSizeSettings)

	// If node role `search` defined add required experimental flag if version less than 2.7
	if helpers.ContainsString(selectedRoles, "search") && helpers.CompareVersions(cr.Spec.General.Version, "2.7.0") {
		jvm += " -Dopensearch.experimental.feature.searchable_snapshot.enabled=true"
	}

	// Supress repeated log messages about a deprecated format for the publish address
	jvm += " -Dopensearch.transport.cname_in_publish_address=true"

	httpPort := helpers.NodePoolHttpPort(cr, &node)
	poolTransportPort := helpers.NodePoolTransportPort(cr, &node)

	startupProbePeriodSeconds := int32(30)
	startupProbeTimeoutSeconds := int32(30)
	startupProbeFailureThreshold := int32(10) // 30s * 10 = 5m time to wait for startup
	startupProbeSuccessThreshold := int32(1)
	startupProbeInitialDelaySeconds := int32(10)
	probeProtocol := "https"
	if !helpers.IsHttpTlsEnabled(cr) {
		probeProtocol = "http"
	}
	probeAuth := "-u \"$(cat /mnt/admin-credentials/username):$(cat /mnt/admin-credentials/password)\""
	probeClientCert := probeClientCertSecret(cr)
	if probeClientCert != "" {
		probeAuth = "--cert /mnt/operator-client-cert/tls.crt --key /mnt/operator-client-cert/tls.key"
	}
	probeCurl := fmt.Sprintf("curl -k %s --silent --fail '%s://localhost:%d'", probeAuth, probeProtocol, httpPort)
	startupProbeCommand := []string{"/bin/bash", "-c", probeCurl}

	readinessProbePeriodSeconds := int32(30)
	readinessProbeTimeoutSeconds := int32(30)
	readinessProbeFailureThreshold := int32(5)
	readinessProbeSuccessThreshold := int32(1)
	readinessProbeInitialDelaySeconds := int32(60)
	readinessProbeCommand := []string{"/bin/bash", "-c", probeCurl}

	livenessProbePeriodSeconds := int32(20)
	livenessProbeTimeoutSeconds := int32(5)
	livenessProbeFailureThreshold := int32(10)
	livenessProbeSuccessThreshold := int32(1)
	livenessProbeInitialDelaySeconds := int32(10)

	if node.Probes != nil {
		if node.Probes.Liveness != nil {
			if node.Probes.Liveness.InitialDelaySeconds > 0 {
				livenessProbeInitialDelaySeconds = node.Probes.Liveness.InitialDelaySeconds
			}

			if node.Probes.Liveness.PeriodSeconds > 0 {
				livenessProbePeriodSeconds = node.Probes.Liveness.PeriodSeconds
			}

			if node.Probes.Liveness.TimeoutSeconds > 0 {
				livenessProbeTimeoutSeconds = node.Probes.Liveness.TimeoutSeconds
			}

			if node.Probes.Liveness.FailureThreshold > 0 {
				livenessProbeFailureThreshold = node.Probes.Liveness.FailureThreshold
			}

			if node.Probes.Liveness.SuccessThreshold > 0 {
				livenessProbeSuccessThreshold = node.Probes.Liveness.SuccessThreshold
			}
		}

		if node.Probes.Startup != nil {
			if node.Probes.Startup.InitialDelaySeconds > 0 {
				startupProbeInitialDelaySeconds = node.Probes.Startup.InitialDelaySeconds
			}

			if node.Probes.Startup.PeriodSeconds > 0 {
				startupProbePeriodSeconds = node.Probes.Startup.PeriodSeconds
			}

			if node.Probes.Startup.TimeoutSeconds > 0 {
				startupProbeTimeoutSeconds = node.Probes.Startup.TimeoutSeconds
			}

			if node.Probes.Startup.FailureThreshold > 0 {
				startupProbeFailureThreshold = node.Probes.Startup.FailureThreshold
			}

			if node.Probes.Startup.SuccessThreshold > 0 {
				startupProbeSuccessThreshold = node.Probes.Startup.SuccessThreshold
			}

			if len(node.Probes.Startup.Command) > 0 {
				startupProbeCommand = node.Probes.Startup.Command
			}
		}

		if node.Probes.Readiness != nil {
			if node.Probes.Readiness.InitialDelaySeconds > 0 {
				readinessProbeInitialDelaySeconds = node.Probes.Readiness.InitialDelaySeconds
			}

			if node.Probes.Readiness.PeriodSeconds > 0 {
				readinessProbePeriodSeconds = node.Probes.Readiness.PeriodSeconds
			}

			if node.Probes.Readiness.TimeoutSeconds > 0 {
				readinessProbeTimeoutSeconds = node.Probes.Readiness.TimeoutSeconds
			}

			if node.Probes.Readiness.FailureThreshold > 0 {
				readinessProbeFailureThreshold = node.Probes.Readiness.FailureThreshold
			}

			if node.Probes.Readiness.SuccessThreshold > 0 {
				readinessProbeSuccessThreshold = node.Probes.Readiness.SuccessThreshold
			}

			if len(node.Probes.Readiness.Command) > 0 {
				readinessProbeCommand = node.Probes.Readiness.Command
			}
		}
	}

	livenessProbe := corev1.Probe{
		PeriodSeconds:       livenessProbePeriodSeconds,
		TimeoutSeconds:      livenessProbeTimeoutSeconds,
		FailureThreshold:    livenessProbeFailureThreshold,
		SuccessThreshold:    livenessProbeSuccessThreshold,
		InitialDelaySeconds: livenessProbeInitialDelaySeconds,
		ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.IntOrString{IntVal: httpPort}}},
	}

	startupProbe := corev1.Probe{
		PeriodSeconds:       startupProbePeriodSeconds,
		TimeoutSeconds:      startupProbeTimeoutSeconds,
		FailureThreshold:    startupProbeFailureThreshold,
		SuccessThreshold:    startupProbeSuccessThreshold,
		InitialDelaySeconds: startupProbeInitialDelaySeconds,
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: startupProbeCommand,
			},
		},
	}

	// Because the http endpoint requires auth we need to do it as a curl script
	readinessProbe := corev1.Probe{
		InitialDelaySeconds: readinessProbeInitialDelaySeconds,
		PeriodSeconds:       readinessProbePeriodSeconds,
		FailureThreshold:    readinessProbeFailureThreshold,
		SuccessThreshold:    readinessProbeSuccessThreshold,
		TimeoutSeconds:      readinessProbeTimeoutSeconds,
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: readinessProbeCommand,
			},
		},
	}

	volumes = append(volumes, corev1.Volume{
		Name: "admin-credentials",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: fmt.Sprintf("%s-admin-password", cr.Name)},
		},
	})
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "admin-credentials",
		MountPath: "/mnt/admin-credentials",
	})
	if probeClientCert != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "operator-client-cert",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: probeClientCert},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "operator-client-cert",
			MountPath: "/mnt/operator-client-cert",
		})
	}

	image := helpers.ResolveImage(cr, &node)
	initHelperImage := helpers.ResolveInitHelperImage(cr)
	resources := cr.Spec.InitHelper.Resources

	startUpCommand := "./opensearch-docker-entrypoint.sh"
	// If a custom command is specified, use it.
	if len(cr.Spec.General.Command) > 0 {
		startUpCommand = cr.Spec.General.Command
	}

	if nodeAttributesEnabled(cr) {
		volumes = append(volumes, nodeAttributesVolume())
		volumeMounts = append(volumeMounts, nodeAttributesVolumeMount(cr))
	}

	var pluginslist []string
	if cr.Spec.General.Monitoring.Enable {
		if cr.Spec.General.Monitoring.PluginURL != "" {
			pluginslist = append(pluginslist, cr.Spec.General.Monitoring.PluginURL)
		} else {
			pluginslist = append(pluginslist, fmt.Sprintf(defaultMonitoringPlugin, cr.Spec.General.Version, cr.Spec.General.Version))
		}
	}

	pluginslist = helpers.RemoveDuplicateStrings(append(pluginslist, cr.Spec.General.PluginsList...))

	mainCommand := helpers.BuildMainCommand("./bin/opensearch-plugin", pluginslist, true, startUpCommand)

	// Source the resolved node attributes before anything — including the plugin
	// installer — so that opensearch.yml placeholders are already resolved when
	// opensearch-plugin reads the config file.
	if nodeAttributesEnabled(cr) {
		mainCommand[len(mainCommand)-1] = nodeAttributesEntrypoint(cr, mainCommand[len(mainCommand)-1])
	}

	podSecurityContext := cr.Spec.General.PodSecurityContext
	securityContext := cr.Spec.General.SecurityContext

	var initContainers []corev1.Container

	if len(node.InitContainers) > 0 {
		initContainers = append(initContainers, node.InitContainers...)
	}

	if nodeAttributesEnabled(cr) {
		initContainers = append(initContainers, nodeAttributesInitContainer(cr, image, resources))
	}

	if !helpers.SkipInitContainer() {
		uid, gid := helpers.ResolveUidGid(cr)
		initContainers = append(initContainers, corev1.Container{
			Name:            "init",
			Image:           initHelperImage.GetImage(),
			ImagePullPolicy: initHelperImage.GetImagePullPolicy(),
			Resources:       resources,
			Command:         []string{"sh", "-c"},
			Args:            []string{helpers.GetChownCommand(uid, gid, opensearchHome+"/data")},
			SecurityContext: helpers.ResolveInitHelperSecurityContext(cr, &corev1.SecurityContext{
				RunAsUser: &runas,
			}),
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      "data",
					MountPath: opensearchHome + "/data",
				},
			},
		})
	}

	// If Keystore Values are set in OpenSearchCluster manifest
	if len(cr.Spec.General.Keystore) > 0 {

		// Add volume and volume mount for keystore
		volumes = append(volumes, corev1.Volume{
			Name: "keystore",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})

		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "keystore",
			MountPath: opensearchHome + "/config/opensearch.keystore",
			SubPath:   "opensearch.keystore",
		})

		initContainerVolumeMounts := []corev1.VolumeMount{
			{
				Name:      "keystore",
				MountPath: "/tmp/keystore",
			},
		}

		// Add volumes and volume mounts for keystore secrets
		for _, keystoreValue := range cr.Spec.General.Keystore {
			volumes = append(volumes, corev1.Volume{
				Name: "keystore-" + keystoreValue.Secret.Name,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: keystoreValue.Secret.Name,
					},
				},
			})

			if len(keystoreValue.KeyMappings) == 0 {
				// If no renames are necessary, mount secret key-value pairs directly
				initContainerVolumeMounts = append(initContainerVolumeMounts, corev1.VolumeMount{
					Name:      "keystore-" + keystoreValue.Secret.Name,
					MountPath: "/tmp/keystoreSecrets/" + keystoreValue.Secret.Name,
				})
			} else {
				keys := helpers.SortedKeys(keystoreValue.KeyMappings)
				for _, oldKey := range keys {
					initContainerVolumeMounts = append(initContainerVolumeMounts, corev1.VolumeMount{
						Name:      "keystore-" + keystoreValue.Secret.Name,
						MountPath: "/tmp/keystoreSecrets/" + keystoreValue.Secret.Name + "/" + keystoreValue.KeyMappings[oldKey],
						SubPath:   oldKey,
					})
				}
			}
		}

		keystoreInitContainer := corev1.Container{
			Name:            "keystore",
			Image:           image.GetImage(),
			ImagePullPolicy: image.GetImagePullPolicy(),
			Resources:       resources,
			Command: []string{
				"sh",
				"-c",
				fmt.Sprintf(`
				#!/usr/bin/env bash
				set -euo pipefail

				if [ ! -f %[1]s/config/opensearch.keystore ]; then
				  %[1]s/bin/opensearch-keystore create
				fi
				for i in /tmp/keystoreSecrets/*/*; do
				  key=$(basename $i)
				  echo "Adding file $i to keystore key $key"
				  %[1]s/bin/opensearch-keystore add-file "$key" "$i" --force
				done

				# Add the bootstrap password since otherwise the opensearch entrypoint tries to do this on startup
				if [ ! -z ${PASSWORD+x} ]; then
				  echo 'Adding env $PASSWORD to keystore as key bootstrap.password'
				  echo "$PASSWORD" | %[1]s/bin/opensearch-keystore add -x bootstrap.password
				fi

				cp -a %[1]s/config/opensearch.keystore /tmp/keystore/
				`, opensearchHome),
			},
			VolumeMounts:    initContainerVolumeMounts,
			SecurityContext: securityContext,
		}

		initContainers = append(initContainers, keystoreInitContainer)
	}

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Name + "-" + node.Component,
			Namespace:   cr.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &node.Replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: matchLabels,
			},
			PodManagementPolicy:                  appsv1.ParallelPodManagement,
			PersistentVolumeClaimRetentionPolicy: cr.Spec.General.PersistentVolumeClaimRetentionPolicy,
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.OnDeleteStatefulSetStrategyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{
					Containers: append([]corev1.Container{
						{
							Env: []corev1.EnvVar{
								{
									Name:  "cluster.initial_master_nodes",
									Value: BootstrapPodName(cr),
								},
								{
									Name:  "discovery.seed_hosts",
									Value: discoverySeedHosts(cr, poolTransportPort),
								},
								{
									Name:  "cluster.name",
									Value: cr.Name,
								},
								{
									Name:  "network.bind_host",
									Value: "0.0.0.0",
								},
								{
									// Make elasticsearch announce its hostname instead of IP so that certificates using the hostname can be verified
									Name:      "network.publish_host",
									ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}},
								},
								{
									Name:  "OPENSEARCH_JAVA_OPTS",
									Value: jvm,
								},
								{
									Name:  "http.port",
									Value: fmt.Sprint(httpPort),
								},
								{
									Name: "OPENSEARCH_INITIAL_ADMIN_PASSWORD",
									ValueFrom: &corev1.EnvVarSource{
										SecretKeyRef: &corev1.SecretKeySelector{
											LocalObjectReference: corev1.LocalObjectReference{
												Name: helpers.GeneratedAdminCredentialsSecretName(cr),
											},
											Key: "password",
										},
									},
								},
							},
							Name:            "opensearch",
							Command:         mainCommand,
							Image:           image.GetImage(),
							ImagePullPolicy: image.GetImagePullPolicy(),
							Resources:       node.Resources,
							Ports: func() []corev1.ContainerPort {
								ports := []corev1.ContainerPort{
									{
										Name:          "http",
										ContainerPort: httpPort,
									},
									{
										Name:          "transport",
										ContainerPort: poolTransportPort,
									},
								}
								// Add gRPC port if enabled
								if grpcPort := getGrpcPort(cr); grpcPort > 0 {
									ports = append(ports, corev1.ContainerPort{
										Name:          "grpc",
										ContainerPort: grpcPort,
									})
								}
								return ports
							}(),
							StartupProbe:    &startupProbe,
							LivenessProbe:   &livenessProbe,
							ReadinessProbe:  &readinessProbe,
							VolumeMounts:    volumeMounts,
							SecurityContext: securityContext,
						},
					}, node.SidecarContainers...),
					InitContainers: initContainers,
					Volumes:        volumes,
					ServiceAccountName: func() string {
						if nodeAttributesEnabled(cr) {
							return NodeAttributesEffectiveServiceAccount(cr)
						}
						return cr.Spec.General.ServiceAccount
					}(),
					NodeSelector:              node.NodeSelector,
					Tolerations:               node.Tolerations,
					Affinity:                  getAffinity(node.Affinity, cr.Name),
					TopologySpreadConstraints: node.TopologySpreadConstraints,
					ImagePullSecrets:          image.ImagePullSecrets,
					PriorityClassName:         node.PriorityClassName,
					SecurityContext:           podSecurityContext,
					HostAliases:               cr.Spec.General.HostAliases,
					HostNetwork:               cr.Spec.General.HostNetwork,
				},
			},
			VolumeClaimTemplates: func() []corev1.PersistentVolumeClaim {
				if node.Persistence == nil || node.Persistence.PVC != nil {
					return []corev1.PersistentVolumeClaim{pvc}
				}
				return []corev1.PersistentVolumeClaim{}
			}(),
			ServiceName: cr.Spec.General.ServiceName,
		},
	}

	// Add node.roles env var
	// For coordinator-only nodes (empty roles), set to "[]" which OpenSearch 3.0+ properly handles as an empty array
	nodeRolesValue := strings.Join(selectedRoles, ",")
	if len(selectedRoles) == 0 {
		nodeRolesValue = "[]"
	}
	sts.Spec.Template.Spec.Containers[0].Env = append(sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  "node.roles",
		Value: nodeRolesValue,
	})

	sts.Spec.Template.Spec.Containers[0].Env = append(sts.Spec.Template.Spec.Containers[0].Env, transportPortEnv(poolTransportPort)...)

	sts.Spec.Template.Spec.Containers[0].Env = append(sts.Spec.Template.Spec.Containers[0].Env, securityDisabledEnv(cr)...)

	// Append additional env vars from cr.Spec.NodePool.env
	sts.Spec.Template.Spec.Containers[0].Env = append(sts.Spec.Template.Spec.Containers[0].Env, node.Env...)

	if cr.Spec.General.SetVMMaxMapCount != nil && *cr.Spec.General.SetVMMaxMapCount {
		initHelperImage := helpers.ResolveInitHelperImage(cr)

		sts.Spec.Template.Spec.InitContainers = append(sts.Spec.Template.Spec.InitContainers, corev1.Container{
			Name:            "init-sysctl",
			Image:           initHelperImage.GetImage(),
			ImagePullPolicy: initHelperImage.GetImagePullPolicy(),
			Resources:       resources,
			Command: []string{
				"sysctl",
				"-w",
				"vm.max_map_count=262144",
			},
			SecurityContext: helpers.ResolveInitHelperSecurityContext(cr, &corev1.SecurityContext{
				Privileged: ptr.To(true),
			}),
		})
	}

	return sts
}

func NewHeadlessServiceForNodePool(cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) *corev1.Service {
	labels := map[string]string{
		helpers.ClusterLabel:  cr.Name,
		helpers.NodePoolLabel: nodePool.Component,
	}

	annotations := make(map[string]string)

	for key, value := range cr.Spec.General.Annotations {
		annotations[key] = value
	}

	for key, value := range nodePool.Annotations {
		annotations[key] = value
	}

	appProtocol := "https"
	if !helpers.IsHttpTlsEnabled(cr) {
		appProtocol = "http"
	}

	httpPort := helpers.NodePoolHttpPort(cr, nodePool)
	poolTransportPort := helpers.NodePoolTransportPort(cr, nodePool)

	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        fmt.Sprintf("%s-%s", cr.Spec.General.ServiceName, nodePool.Component),
			Namespace:   cr.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Ports: []corev1.ServicePort{
				{
					Name:        "http",
					Protocol:    "TCP",
					Port:        httpPort,
					TargetPort:  intstr.FromInt32(httpPort),
					AppProtocol: &appProtocol,
				},
				{
					Name:       "transport",
					Protocol:   "TCP",
					Port:       poolTransportPort,
					TargetPort: intstr.FromInt32(poolTransportPort),
				},
			},
			Selector: labels,
			Type:     "",
		},
	}
}

func NewServiceForCR(cr *opensearchv1.OpenSearchCluster) *corev1.Service {
	labels := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}

	httpAppProtocol := "https"
	if !helpers.IsHttpTlsEnabled(cr) {
		httpAppProtocol = "http"
	}

	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        cr.Spec.General.ServiceName,
			Namespace:   cr.Namespace,
			Labels:      labels,
			Annotations: cr.Spec.General.Annotations,
		},
		Spec: corev1.ServiceSpec{
			Ports: func() []corev1.ServicePort {
				ports := []corev1.ServicePort{
					{
						Name:        "http",
						Protocol:    "TCP",
						Port:        helpers.HttpPort(cr),
						TargetPort:  httpTargetPort(cr),
						AppProtocol: &httpAppProtocol,
					},
					{
						Name:       "transport",
						Protocol:   "TCP",
						Port:       helpers.TransportPort(cr),
						TargetPort: transportTargetPort(cr),
					},
					{
						Name:     "metrics",
						Protocol: "TCP",
						Port:     9600,
						TargetPort: intstr.IntOrString{
							IntVal: 9600,
							StrVal: "9600",
						},
					},
					{
						Name:     "rca",
						Protocol: "TCP",
						Port:     9650,
						TargetPort: intstr.IntOrString{
							IntVal: 9650,
							StrVal: "9650",
						},
					},
				}
				// Add gRPC port if enabled
				if grpcPort := getGrpcPort(cr); grpcPort > 0 {
					grpcAppProtocol := "grpc"
					ports = append(ports, corev1.ServicePort{
						Name:     "grpc",
						Protocol: "TCP",
						Port:     grpcPort,
						TargetPort: intstr.IntOrString{
							IntVal: grpcPort,
						},
						AppProtocol: &grpcAppProtocol,
					})
				}
				return ports
			}(),
			Selector: labels,
			Type:     "",
		},
	}
}

func NewDiscoveryServiceForCR(cr *opensearchv1.OpenSearchCluster) *corev1.Service {
	labels := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DiscoveryServiceName(cr),
			Namespace: cr.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			PublishNotReadyAddresses: true,
			Ports: []corev1.ServicePort{
				{
					Name:       "transport",
					Protocol:   "TCP",
					Port:       helpers.TransportPort(cr),
					TargetPort: transportTargetPort(cr),
				},
			},
			ClusterIP: corev1.ClusterIPNone,
			Selector:  labels,
		},
	}
}

func NewNodePortService(cr *opensearchv1.OpenSearchCluster) *corev1.Service {
	labels := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}

	appProtocol := "https"
	if !helpers.IsHttpTlsEnabled(cr) {
		appProtocol = "http"
	}

	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Spec.General.ServiceName + "-exposed",
			Namespace: cr.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{
					Name:        "http",
					Protocol:    "TCP",
					Port:        helpers.HttpPort(cr),
					TargetPort:  httpTargetPort(cr),
					AppProtocol: &appProtocol,
				},
			},
			Selector: labels,
			Type:     "NodePort",
		},
	}
}

func NewBootstrapPod(
	cr *opensearchv1.OpenSearchCluster,
	volumes []corev1.Volume,
	volumeMounts []corev1.VolumeMount,
) *corev1.Pod {
	labels := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}

	// Merge Bootstrap.Labels into labels
	if cr.Spec.Bootstrap.Labels != nil {
		for k, v := range cr.Spec.Bootstrap.Labels {
			labels[k] = v
		}
	}

	resources := cr.Spec.Bootstrap.Resources

	jvmHeapSizeSettings := helpers.CalculateJvmHeapSizeSettings(cr.Spec.Bootstrap.Resources.Requests.Memory())
	jvm := helpers.AppendJvmHeapSizeSettings(cr.Spec.Bootstrap.Jvm, jvmHeapSizeSettings)

	image := helpers.ResolveImage(cr, nil)
	initHelperImage := helpers.ResolveInitHelperImage(cr)
	masterRole := helpers.ResolveClusterManagerRole(cr.Spec.General.Version)

	probe := corev1.Probe{
		PeriodSeconds:       20,
		TimeoutSeconds:      5,
		FailureThreshold:    10,
		SuccessThreshold:    1,
		InitialDelaySeconds: 10,
		ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.IntOrString{IntVal: helpers.HttpPort(cr)}}},
	}

	// The bootstrap pod carries only the cluster label, which is also the selector of the
	// cluster Service and of the "-exposed" NodePort Service, so without a readiness probe it
	// becomes a load balanced endpoint for client traffic while the cluster is still forming
	// (#965). It is a temporary seed node and has no business serving clients: a readiness
	// probe that never succeeds keeps it out of those Services, while the headless discovery
	// Service still resolves it because it publishes not-ready addresses.
	neverReadyProbe := corev1.Probe{
		PeriodSeconds:    3600,
		FailureThreshold: 1,
		SuccessThreshold: 1,
		TimeoutSeconds:   1,
		ProbeHandler:     corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"/bin/false"}}},
	}

	// Use persistent storage for bootstrap pod to maintain cluster state across restarts
	// This prevents cluster formation failures when the bootstrap pod restarts during initialization
	volumes = append(volumes, corev1.Volume{
		Name: "data",
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: fmt.Sprintf("%s-bootstrap-data", cr.Name),
			},
		},
	})

	opensearchHome := cr.Spec.General.GetOpenSearchHome()
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "data",
		MountPath: opensearchHome + "/data",
	})

	podSecurityContext := cr.Spec.General.PodSecurityContext
	securityContext := cr.Spec.General.SecurityContext

	env := []corev1.EnvVar{
		{
			Name:  "cluster.initial_master_nodes",
			Value: BootstrapPodName(cr),
		},
		{
			Name:  "discovery.seed_hosts",
			Value: discoverySeedHosts(cr, helpers.TransportPort(cr)),
		},
		{
			Name:  "cluster.name",
			Value: cr.Name,
		},
		{
			Name:  "network.bind_host",
			Value: "0.0.0.0",
		},
		{
			// Make elasticsearch announce its hostname instead of IP so that certificates using the hostname can be verified
			Name:      "network.publish_host",
			ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"}},
		},
		{
			Name:  "OPENSEARCH_JAVA_OPTS",
			Value: jvm,
		},
		{
			Name:  "node.roles",
			Value: masterRole,
		},
		{
			Name:  "http.port",
			Value: fmt.Sprint(helpers.HttpPort(cr)),
		},
	}
	env = append(env, transportPortEnv(helpers.TransportPort(cr))...)

	// Add OPENSEARCH_INITIAL_ADMIN_PASSWORD from admin credentials secret
	generatedSecretName := helpers.GeneratedAdminCredentialsSecretName(cr)
	secretRef := corev1.LocalObjectReference{Name: generatedSecretName}
	env = append(env, corev1.EnvVar{
		Name: "OPENSEARCH_INITIAL_ADMIN_PASSWORD",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: secretRef,
				Key:                  "password",
			},
		},
	})

	env = append(env, securityDisabledEnv(cr)...)

	// Add Bootstrap.Env
	if cr.Spec.Bootstrap.Env != nil {
		env = append(env, cr.Spec.Bootstrap.Env...)
	}

	var initContainers []corev1.Container
	if len(cr.Spec.Bootstrap.InitContainers) > 0 {
		initContainers = append(initContainers, cr.Spec.Bootstrap.InitContainers...)
	}

	if !helpers.SkipInitContainer() {
		uid, gid := helpers.ResolveUidGid(cr)
		initContainers = append(initContainers, corev1.Container{
			Name:            "init",
			Image:           initHelperImage.GetImage(),
			ImagePullPolicy: initHelperImage.GetImagePullPolicy(),
			Resources:       cr.Spec.InitHelper.Resources,
			Command:         []string{"sh", "-c"},
			Args:            []string{helpers.GetChownCommand(uid, gid, opensearchHome+"/data")},
			SecurityContext: helpers.ResolveInitHelperSecurityContext(cr, &corev1.SecurityContext{
				RunAsUser: ptr.To(int64(0)),
			}),
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      "data",
					MountPath: opensearchHome + "/data",
				},
			},
		})
	}

	// If Keystore Values are set in OpenSearchCluster manifest
	if len(cr.Spec.Bootstrap.Keystore) > 0 {

		// Add volume and volume mount for keystore
		volumes = append(volumes, corev1.Volume{
			Name: "keystore",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})

		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "keystore",
			MountPath: opensearchHome + "/config/opensearch.keystore",
			SubPath:   "opensearch.keystore",
		})

		initContainerVolumeMounts := []corev1.VolumeMount{
			{
				Name:      "keystore",
				MountPath: "/tmp/keystore",
			},
		}

		// Add volumes and volume mounts for keystore secrets
		for _, keystoreValue := range cr.Spec.Bootstrap.Keystore {
			volumes = append(volumes, corev1.Volume{
				Name: "keystore-" + keystoreValue.Secret.Name,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: keystoreValue.Secret.Name,
					},
				},
			})

			if len(keystoreValue.KeyMappings) == 0 {
				// If no renames are necessary, mount secret key-value pairs directly
				initContainerVolumeMounts = append(initContainerVolumeMounts, corev1.VolumeMount{
					Name:      "keystore-" + keystoreValue.Secret.Name,
					MountPath: "/tmp/keystoreSecrets/" + keystoreValue.Secret.Name,
				})
			} else {
				keys := helpers.SortedKeys(keystoreValue.KeyMappings)
				for _, oldKey := range keys {
					initContainerVolumeMounts = append(initContainerVolumeMounts, corev1.VolumeMount{
						Name:      "keystore-" + keystoreValue.Secret.Name,
						MountPath: "/tmp/keystoreSecrets/" + keystoreValue.Secret.Name + "/" + keystoreValue.KeyMappings[oldKey],
						SubPath:   oldKey,
					})
				}
			}
		}

		keystoreInitContainer := corev1.Container{
			Name:            "keystore",
			Image:           image.GetImage(),
			ImagePullPolicy: image.GetImagePullPolicy(),
			Resources:       resources,
			Command: []string{
				"sh",
				"-c",
				fmt.Sprintf(`
				#!/usr/bin/env bash
				set -euo pipefail

				if [ ! -f %[1]s/config/opensearch.keystore ]; then
				  %[1]s/bin/opensearch-keystore create
				fi
				for i in /tmp/keystoreSecrets/*/*; do
				  key=$(basename $i)
				  echo "Adding file $i to keystore key $key"
				  %[1]s/bin/opensearch-keystore add-file "$key" "$i" --force
				done

				# Add the bootstrap password since otherwise the opensearch entrypoint tries to do this on startup
				if [ ! -z ${PASSWORD+x} ]; then
				  echo 'Adding env $PASSWORD to keystore as key bootstrap.password'
				  echo "$PASSWORD" | %[1]s/bin/opensearch-keystore add -x bootstrap.password
				fi

				cp -a %[1]s/config/opensearch.keystore /tmp/keystore/
				`, opensearchHome),
			},
			VolumeMounts:    initContainerVolumeMounts,
			SecurityContext: securityContext,
		}

		initContainers = append(initContainers, keystoreInitContainer)
	}

	// Use General.HostAliases by default, overwrite with Bootstrap.HostAliases if set
	hostAliases := cr.Spec.General.HostAliases
	if cr.Spec.Bootstrap.HostAliases != nil {
		hostAliases = cr.Spec.Bootstrap.HostAliases
	}

	startUpCommand := "./opensearch-docker-entrypoint.sh"

	// The bootstrap pod mounts the same opensearch.yml as the node pools, so it
	// must resolve the node.attr.* placeholders too. Reuse the init container
	// (with the bootstrap resources) to populate them before startup.
	if nodeAttributesEnabled(cr) {
		volumes = append(volumes, nodeAttributesVolume())
		volumeMounts = append(volumeMounts, nodeAttributesVolumeMount(cr))
		initContainers = append(initContainers, nodeAttributesInitContainer(cr, image, resources))
	}

	// Use General.PluginsList by default, override with Bootstrap.PluginsList if set
	pluginslist := cr.Spec.General.PluginsList
	if len(cr.Spec.Bootstrap.PluginsList) > 0 {
		pluginslist = cr.Spec.Bootstrap.PluginsList
	}
	pluginslist = helpers.RemoveDuplicateStrings(pluginslist)
	mainCommand := helpers.BuildMainCommand("./bin/opensearch-plugin", pluginslist, true, startUpCommand)

	// Source the resolved node attributes before anything — including the plugin
	// installer — so that opensearch.yml placeholders are already resolved when
	// opensearch-plugin reads the config file.
	if nodeAttributesEnabled(cr) {
		mainCommand[len(mainCommand)-1] = nodeAttributesEntrypoint(cr, mainCommand[len(mainCommand)-1])
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        BootstrapPodName(cr),
			Namespace:   cr.Namespace,
			Labels:      labels,
			Annotations: cr.Spec.Bootstrap.Annotations,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Env:             env,
					Name:            "opensearch",
					Command:         mainCommand,
					Image:           image.GetImage(),
					ImagePullPolicy: image.GetImagePullPolicy(),
					Resources:       resources,
					Ports: func() []corev1.ContainerPort {
						ports := []corev1.ContainerPort{
							{
								Name:          "http",
								ContainerPort: helpers.HttpPort(cr),
							},
							{
								Name:          "transport",
								ContainerPort: helpers.TransportPort(cr),
							},
						}
						// Add gRPC port if enabled
						if grpcPort := getGrpcPort(cr); grpcPort > 0 {
							ports = append(ports, corev1.ContainerPort{
								Name:          "grpc",
								ContainerPort: grpcPort,
							})
						}
						return ports
					}(),
					StartupProbe:    &probe,
					LivenessProbe:   &probe,
					ReadinessProbe:  &neverReadyProbe,
					VolumeMounts:    volumeMounts,
					SecurityContext: securityContext,
				},
			},
			InitContainers: initContainers,
			Volumes:        volumes,
			ServiceAccountName: func() string {
				if nodeAttributesEnabled(cr) {
					return NodeAttributesEffectiveServiceAccount(cr)
				}
				return cr.Spec.General.ServiceAccount
			}(),
			NodeSelector:      cr.Spec.Bootstrap.NodeSelector,
			Tolerations:       cr.Spec.Bootstrap.Tolerations,
			Affinity:          getAffinity(cr.Spec.Bootstrap.Affinity, cr.Name),
			ImagePullSecrets:  image.ImagePullSecrets,
			SecurityContext:   podSecurityContext,
			HostAliases:       hostAliases,
			PriorityClassName: cr.Spec.Bootstrap.PriorityClassName,
			HostNetwork:       cr.Spec.General.HostNetwork,
		},
	}

	if cr.Spec.General.SetVMMaxMapCount != nil && *cr.Spec.General.SetVMMaxMapCount {
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
			Name:            "init-sysctl",
			Image:           initHelperImage.GetImage(),
			ImagePullPolicy: initHelperImage.GetImagePullPolicy(),
			Resources:       cr.Spec.InitHelper.Resources,
			Command: []string{
				"sysctl",
				"-w",
				"vm.max_map_count=262144",
			},
			SecurityContext: helpers.ResolveInitHelperSecurityContext(cr, &corev1.SecurityContext{
				Privileged: ptr.To(true),
			}),
		})
	}

	return pod
}

func PortForCluster(cr *opensearchv1.OpenSearchCluster) int32 {
	return helpers.HttpPort(cr)
}

// transportPortEnv sets transport.port only when it differs from the OpenSearch default,
// so that the pod templates of clusters without custom ports stay unchanged.
func transportPortEnv(port int32) []corev1.EnvVar {
	if port == helpers.DefaultTransportPort {
		return nil
	}
	return []corev1.EnvVar{{Name: "transport.port", Value: fmt.Sprint(port)}}
}

// discoverySeedHosts returns the discovery.seed_hosts value for a node listening on
// ownTransportPort. A seed host without a port is contacted on the node's own transport
// port, so explicit ports are only listed when the bootstrap pod or a cluster-manager
// pool listens on a different one.
func discoverySeedHosts(cr *opensearchv1.OpenSearchCluster, ownTransportPort int32) string {
	ports := []int32{helpers.TransportPort(cr)}
	for i := range cr.Spec.NodePools {
		pool := &cr.Spec.NodePools[i]
		if !helpers.HasManagerRole(pool) {
			continue
		}
		if port := helpers.NodePoolTransportPort(cr, pool); !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	service := DiscoveryServiceName(cr)
	if len(ports) == 1 && ports[0] == ownTransportPort {
		return service
	}
	slices.Sort(ports)
	hosts := make([]string, 0, len(ports))
	for _, port := range ports {
		hosts = append(hosts, fmt.Sprintf("%s:%d", service, port))
	}
	return strings.Join(hosts, ",")
}

// httpTargetPort is the target of the cluster-wide http service ports. Node pools may
// listen on their own port, in which case the named container port is targeted.
func httpTargetPort(cr *opensearchv1.OpenSearchCluster) intstr.IntOrString {
	for i := range cr.Spec.NodePools {
		if helpers.NodePoolHttpPort(cr, &cr.Spec.NodePools[i]) != helpers.HttpPort(cr) {
			return intstr.FromString("http")
		}
	}
	return intstr.FromInt32(helpers.HttpPort(cr))
}

// transportTargetPort is the transport counterpart of httpTargetPort.
func transportTargetPort(cr *opensearchv1.OpenSearchCluster) intstr.IntOrString {
	for i := range cr.Spec.NodePools {
		if helpers.NodePoolTransportPort(cr, &cr.Spec.NodePools[i]) != helpers.TransportPort(cr) {
			return intstr.FromString("transport")
		}
	}
	return intstr.FromInt32(helpers.TransportPort(cr))
}

// getGrpcPort extracts the first port from the gRPC port configuration
// Port can be a range like "9400-9500" or a single port like "9400"
// Returns the first port in the range, or 9400 as default
func getGrpcPort(cr *opensearchv1.OpenSearchCluster) int32 {
	grpcConfig := cr.Spec.General.Grpc
	if grpcConfig == nil || !grpcConfig.Enable {
		return 0
	}

	port := grpcConfig.Port
	if port == "" {
		port = "9400-9500"
	}

	// Extract first port from range (e.g., "9400-9500" -> 9400)
	parts := strings.Split(port, "-")
	if len(parts) > 0 {
		if firstPort, err := strconv.ParseInt(parts[0], 10, 32); err == nil && firstPort > 0 {
			return int32(firstPort)
		}
	}

	return 9400 // Default
}

func URLForCluster(cr *opensearchv1.OpenSearchCluster) string {
	return helpers.ClusterURL(cr)
}

func PasswordSecret(cr *opensearchv1.OpenSearchCluster, username, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-admin-password", cr.Name),
			Namespace: cr.Namespace,
		},
		StringData: map[string]string{
			"username": username,
			"password": password,
		},
	}
}

func DnsOfService(cr *opensearchv1.OpenSearchCluster) string {
	return fmt.Sprintf("%s.%s", cr.Spec.General.ServiceName, cr.Namespace)
}

func StsName(cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) string {
	return cr.Name + "-" + nodePool.Component
}

func DiscoveryServiceName(cr *opensearchv1.OpenSearchCluster) string {
	return fmt.Sprintf("%s-discovery", cr.Name)
}

func BootstrapPodName(cr *opensearchv1.OpenSearchCluster) string {
	return fmt.Sprintf("%s-bootstrap-0", cr.Name)
}

func NewBootstrapPVC(cr *opensearchv1.OpenSearchCluster) *corev1.PersistentVolumeClaim {
	labels := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}

	// Use default storage class and ReadWriteOnce access mode
	// The bootstrap pod only needs a small amount of storage for cluster metadata
	storageSize := resource.MustParse("1Gi")
	if !cr.Spec.Bootstrap.DiskSize.IsZero() {
		storageSize = cr.Spec.Bootstrap.DiskSize
	}

	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-bootstrap-data", cr.Name),
			Namespace: cr.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: storageSize,
				},
			},
			StorageClassName: cr.Spec.Bootstrap.StorageClassName,
		},
	}
}

func STSInNodePools(sts appsv1.StatefulSet, nodepools []opensearchv1.NodePool) bool {
	for _, nodepool := range nodepools {
		if sts.Labels[helpers.NodePoolLabel] == nodepool.Component {
			return true
		}
	}
	return false
}

func NewSecurityconfigUpdateJob(
	instance *opensearchv1.OpenSearchCluster,
	jobName string,
	namespace string,
	checksum string,
	userChecksum string,
	adminCertName string,
	adminCASecretName string,
	cmdArg string,
	volumes []corev1.Volume,
	volumeMounts []corev1.VolumeMount,
) batchv1.Job {
	// Dummy node spec required to resolve image
	node := opensearchv1.NodePool{
		Component: "securityconfig",
	}

	adminCertVolume := corev1.Volume{
		Name: "admin-cert",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: adminCertName},
		},
	}
	if adminCASecretName != "" {
		adminCertVolume = corev1.Volume{
			Name: "admin-cert",
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{
							Secret: &corev1.SecretProjection{
								LocalObjectReference: corev1.LocalObjectReference{Name: adminCertName},
								Items: []corev1.KeyToPath{
									{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
									{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
								},
							},
						},
						{
							Secret: &corev1.SecretProjection{
								LocalObjectReference: corev1.LocalObjectReference{Name: adminCASecretName},
								Items: []corev1.KeyToPath{
									{Key: "ca.crt", Path: "ca.crt"},
								},
							},
						},
					},
				},
			},
		}
	}
	volumes = append(volumes, adminCertVolume)
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		Name:      "admin-cert",
		MountPath: "/certs",
	})

	annotations := map[string]string{
		securityconfigChecksumAnnotation:     checksum,
		securityconfigUserChecksumAnnotation: userChecksum,
	}
	terminationGracePeriodSeconds := int64(5)
	// No Job-level pod retry: the securityconfig reconciler owns retries and
	// re-creates a failed job with exponential backoff. A second pod attempt
	// started by the Job controller would re-run securityadmin.sh, which
	// replaces whole security documents, with the same input, and since the
	// reconciler acts on Failed as soon as it is observed it would delete the
	// job (and kill that second pod mid-apply) anyway.
	backoffLimit := int32(0)
	activeDeadlineSeconds := int64(2400)

	image := helpers.ResolveImage(instance, &node)
	securityContext := instance.Spec.General.SecurityContext
	podSecurityContext := instance.Spec.General.PodSecurityContext
	updateJobConfig := instance.Spec.Security.GetConfig().GetUpdateJob()
	resources := updateJobConfig.Resources
	priorityClassName := updateJobConfig.PriorityClassName
	tolerations := updateJobConfig.Tolerations
	nodeSelector := updateJobConfig.NodeSelector
	affinity := updateJobConfig.Affinity

	// Build labels for Job and Pod template
	jobLabels := map[string]string{
		helpers.JobLabel: jobName,
	}
	podLabels := map[string]string{
		helpers.JobLabel: jobName,
	}

	// Merge user-provided labels
	if updateJobConfig.Labels != nil {
		for k, v := range updateJobConfig.Labels {
			jobLabels[k] = v
			podLabels[k] = v
		}
	}

	return batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        jobName,
			Namespace:   namespace,
			Annotations: annotations,
			Labels:      jobLabels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &activeDeadlineSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Name:   jobName,
					Labels: podLabels,
				},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: &terminationGracePeriodSeconds,
					Containers: []corev1.Container{{
						Name:            "updater",
						Image:           image.GetImage(),
						ImagePullPolicy: image.GetImagePullPolicy(),
						Resources:       resources,
						Command:         []string{"/bin/bash", "-c"},
						Args:            []string{cmdArg},
						VolumeMounts:    volumeMounts,
						SecurityContext: securityContext,
					}},
					ServiceAccountName: instance.Spec.General.ServiceAccount,
					Volumes:            volumes,
					RestartPolicy:      corev1.RestartPolicyNever,
					ImagePullSecrets:   image.ImagePullSecrets,
					SecurityContext:    podSecurityContext,
					PriorityClassName:  priorityClassName,
					HostNetwork:        instance.Spec.General.HostNetwork,
					Tolerations:        tolerations,
					NodeSelector:       nodeSelector,
					Affinity:           affinity,
				},
			},
		},
	}
}

func AllMastersReady(ctx context.Context, k8sClient client.Client, cr *opensearchv1.OpenSearchCluster) bool {
	wrappedClient := k8s.NewK8sClient(k8sClient, ctx)
	checkedMasterPool := false
	for _, nodePool := range cr.Spec.NodePools {
		masterRole := helpers.ResolveClusterManagerRole(cr.Spec.General.Version)
		if !helpers.ContainsString(helpers.MapClusterRoles(nodePool.Roles, cr.Spec.General.Version), masterRole) {
			continue
		}
		checkedMasterPool = true
		sts := &appsv1.StatefulSet{}
		if err := k8sClient.Get(ctx, types.NamespacedName{
			Name:      StsName(cr, &nodePool),
			Namespace: cr.Namespace,
		}, sts); err != nil {
			return false
		}
		readyReplicas, err := helpers.ReadyReplicasForNodePool(wrappedClient, cr, &nodePool)
		if err != nil {
			return false
		}
		if readyReplicas != ptr.Deref(sts.Spec.Replicas, int32(1)) {
			return false
		}
	}
	// If there is no cluster-manager node pool defined in the spec, return false.
	return checkedMasterPool
}

// HasRetainedMasterPVC reports whether ordinal 0 of any cluster-manager pool already has a
// data PVC (left behind by a previous incarnation of the same cluster, since the operator
// never deletes node pool PVCs). Such a cluster re-forms from disk and ignores
// cluster.initial_master_nodes, so a bootstrap pod would only start a second, unrelated
// cluster that no node ever joins.
// An existing-but-empty PVC (pre-provisioned, or a cluster that never formed) is
// indistinguishable here; delete the pool PVCs to force a fresh bootstrap.
// Non-NotFound API errors are returned so the caller can fail closed and retry rather than
// treating a transient failure as "no retained PVC".
func HasRetainedMasterPVC(ctx context.Context, k8sClient client.Client, cr *opensearchv1.OpenSearchCluster) (bool, error) {
	for i := range cr.Spec.NodePools {
		pool := &cr.Spec.NodePools[i]
		if !helpers.HasManagerRole(pool) || (pool.Persistence != nil && pool.Persistence.PVC == nil) {
			continue
		}
		pvc := &corev1.PersistentVolumeClaim{}
		err := k8sClient.Get(ctx, types.NamespacedName{
			Name:      "data-" + StsName(cr, pool) + "-0",
			Namespace: cr.Namespace,
		}, pvc)
		if err == nil {
			return true, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

// ExpectedMasterNodeNames returns the pod names of all cluster-manager-eligible replicas.
// Node names default to the pod hostname, so these match the names reported by _cat/nodes.
func ExpectedMasterNodeNames(cr *opensearchv1.OpenSearchCluster) []string {
	masterRole := helpers.ResolveClusterManagerRole(cr.Spec.General.Version)
	var names []string
	for _, pool := range cr.Spec.NodePools {
		if !helpers.ContainsString(helpers.MapClusterRoles(pool.Roles, cr.Spec.General.Version), masterRole) {
			continue
		}
		for i := int32(0); i < pool.Replicas; i++ {
			names = append(names, fmt.Sprintf("%s-%d", StsName(cr, &pool), i))
		}
	}
	return names
}

func NetworkPolicyName(cr *opensearchv1.OpenSearchCluster) string {
	return cr.Name + "-network-policy"
}

// NewNetworkPolicyForCR builds the ingress-only NetworkPolicy for cluster pods.
// When the feature is disabled the returned object has only metadata so the
// reconciler can delete any previously created policy.
func NewNetworkPolicyForCR(cr *opensearchv1.OpenSearchCluster) *networkingv1.NetworkPolicy {
	np := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NetworkPolicy",
			APIVersion: networkingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      NetworkPolicyName(cr),
			Namespace: cr.Namespace,
			Labels: map[string]string{
				helpers.ClusterLabel: cr.Name,
			},
		},
	}
	if !cr.Spec.General.NetworkPolicy.Enable {
		return np
	}

	clusterPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{helpers.ClusterLabel: cr.Name},
		},
	}
	dashboardsPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{dashboardsSelectorLabel: cr.Name},
		},
	}
	securityconfigPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{helpers.JobLabel: cr.Name + "-securityconfig-update"},
		},
	}

	ingress := []networkingv1.NetworkPolicyIngressRule{
		{
			From:  []networkingv1.NetworkPolicyPeer{clusterPeer},
			Ports: clusterNetworkPolicyPorts(cr),
		},
		{
			From:  []networkingv1.NetworkPolicyPeer{dashboardsPeer},
			Ports: httpNetworkPolicyPorts(cr),
		},
		{
			From:  []networkingv1.NetworkPolicyPeer{securityconfigPeer},
			Ports: httpNetworkPolicyPorts(cr),
		},
	}

	if operatorNS := helpers.OperatorNamespace(); operatorNS != "" {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
			From: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{corev1.LabelMetadataName: operatorNS},
				},
			}},
			Ports: httpNetworkPolicyPorts(cr),
		})
	}

	if extra := cr.Spec.General.NetworkPolicy.ExtraIngress; len(extra) > 0 {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
			From:  extra,
			Ports: clusterNetworkPolicyPorts(cr),
		})
	}

	np.Spec = networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{
			MatchLabels: map[string]string{helpers.ClusterLabel: cr.Name},
		},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress:     ingress,
	}
	return np
}

func tcpNetworkPolicyPort(port int32) networkingv1.NetworkPolicyPort {
	p := intstr.FromInt32(port)
	proto := corev1.ProtocolTCP
	return networkingv1.NetworkPolicyPort{
		Protocol: &proto,
		Port:     &p,
	}
}

// nodePoolPorts returns the distinct ports node pools use in addition to the cluster-wide one.
func nodePoolPorts(cr *opensearchv1.OpenSearchCluster, clusterPort int32, poolPort func(*opensearchv1.NodePool) int32) []int32 {
	var ports []int32
	for i := range cr.Spec.NodePools {
		port := poolPort(&cr.Spec.NodePools[i])
		if port != clusterPort && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	return ports
}

func nodePoolHttpPorts(cr *opensearchv1.OpenSearchCluster) []int32 {
	return nodePoolPorts(cr, helpers.HttpPort(cr), func(pool *opensearchv1.NodePool) int32 {
		return helpers.NodePoolHttpPort(cr, pool)
	})
}

func nodePoolTransportPorts(cr *opensearchv1.OpenSearchCluster) []int32 {
	return nodePoolPorts(cr, helpers.TransportPort(cr), func(pool *opensearchv1.NodePool) int32 {
		return helpers.NodePoolTransportPort(cr, pool)
	})
}

func httpNetworkPolicyPorts(cr *opensearchv1.OpenSearchCluster) []networkingv1.NetworkPolicyPort {
	ports := []networkingv1.NetworkPolicyPort{tcpNetworkPolicyPort(PortForCluster(cr))}
	for _, port := range nodePoolHttpPorts(cr) {
		ports = append(ports, tcpNetworkPolicyPort(port))
	}
	return ports
}

func clusterNetworkPolicyPorts(cr *opensearchv1.OpenSearchCluster) []networkingv1.NetworkPolicyPort {
	ports := []networkingv1.NetworkPolicyPort{
		tcpNetworkPolicyPort(PortForCluster(cr)),
		tcpNetworkPolicyPort(helpers.TransportPort(cr)),
		tcpNetworkPolicyPort(metricsPort),
		tcpNetworkPolicyPort(rcaPort),
	}
	if grpcPort := getGrpcPort(cr); grpcPort > 0 {
		ports = append(ports, tcpNetworkPolicyPort(grpcPort))
	}
	for _, port := range append(nodePoolHttpPorts(cr), nodePoolTransportPorts(cr)...) {
		ports = append(ports, tcpNetworkPolicyPort(port))
	}
	return ports
}

func NewServiceMonitor(cr *opensearchv1.OpenSearchCluster) *monitoring.ServiceMonitor {
	labels := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}
	selector := metav1.LabelSelector{
		MatchLabels: labels,
		// Needed so only the pool-specific service is matched, otherwise there would be double scraping
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      helpers.NodePoolLabel,
				Operator: metav1.LabelSelectorOpExists,
			},
		},
	}

	namespaceSelector := monitoring.NamespaceSelector{
		Any:        false,
		MatchNames: []string{cr.Namespace},
	}

	if cr.Spec.General.Monitoring.ScrapeInterval == "" {
		cr.Spec.General.Monitoring.ScrapeInterval = "30s"
	}
	user := monitoring.BasicAuth{}

	monitorUser := cr.Spec.General.Monitoring.MonitoringUserSecret
	var basicAuthSecret string
	if monitorUser == "" {
		basicAuthSecret = cr.Name + "-admin-password"
		// Use admin credentials if no separate monitoring user was defined
	} else {
		basicAuthSecret = cr.Spec.General.Monitoring.MonitoringUserSecret
	}

	user = monitoring.BasicAuth{
		Username: corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: basicAuthSecret},
			Key:                  "username",
		},
		Password: corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: basicAuthSecret},
			Key:                  "password",
		},
	}

	var tlsconfig *monitoring.TLSConfig
	if cr.Spec.General.Monitoring.TLSConfig != nil {
		safetlsconfig := monitoring.SafeTLSConfig{
			ServerName:         ptr.To(cr.Spec.General.Monitoring.TLSConfig.ServerName),
			InsecureSkipVerify: ptr.To(cr.Spec.General.Monitoring.TLSConfig.InsecureSkipVerify),
		}

		tlsconfig = &monitoring.TLSConfig{
			SafeTLSConfig: safetlsconfig,
		}
	} else {
		tlsconfig = nil
	}

	monitorLabel := map[string]string{
		helpers.ClusterLabel: cr.Name,
	}
	for k, v := range cr.Spec.General.Monitoring.Labels {
		monitorLabel[k] = v
	}

	scheme := "https"
	if !helpers.IsHttpTlsEnabled(cr) {
		scheme = "http"
	}

	return &monitoring.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name + "-monitor",
			Namespace: cr.Namespace,
			Labels:    monitorLabel,
		},
		Spec: monitoring.ServiceMonitorSpec{
			JobLabel: cr.Name + "-monitor",
			TargetLabels: []string{
				helpers.ClusterLabel,
			},
			PodTargetLabels: []string{
				helpers.ClusterLabel,
			},
			Endpoints: []monitoring.Endpoint{
				{
					Port:                 "http",
					TargetPort:           nil,
					Path:                 "/_prometheus/metrics",
					Interval:             monitoring.Duration(cr.Spec.General.Monitoring.ScrapeInterval),
					TLSConfig:            tlsconfig,
					HonorLabels:          false,
					BasicAuth:            &user,
					Scheme:               scheme,
					RelabelConfigs:       cr.Spec.General.Monitoring.Relabelings,
					MetricRelabelConfigs: cr.Spec.General.Monitoring.MetricRelabelings,
				},
			},
			Selector:          selector,
			NamespaceSelector: namespaceSelector,
		},
	}
}
