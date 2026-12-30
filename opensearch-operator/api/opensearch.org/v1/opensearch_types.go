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

package v1

import (
	"strings"

	monitoring "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	PhasePending   = "PENDING"
	PhaseRunning   = "RUNNING"
	PhaseUpgrading = "UPGRADING"
)

// Condition types and reasons written to ClusterStatus.Conditions.
const (
	ConditionReady       = "Ready"
	ConditionProgressing = "Progressing"
	ConditionDegraded    = "Degraded"

	ReasonReconciled            = "Reconciled"
	ReasonReconciling           = "Reconciling"
	ReasonInitializing          = "Initializing"
	ReasonSecurityConfigPending = "SecurityConfigPending"
	ReasonUpgrading             = "Upgrading"
	ReasonScaling               = "Scaling"
	ReasonRollingRestart        = "RollingRestart"
	ReasonClusterUnreachable    = "ClusterUnreachable"
	ReasonPodsNotReady          = "PodsNotReady"
	ReasonAsExpected            = "AsExpected"
	ReasonClusterRed            = "ClusterRed"
	ReasonStuckPod              = "StuckPod"
	ReasonDrainStalled          = "DrainStalled"
	ReasonReconcileError        = "ReconcileError"
)

// OpenSearchHealth is the health of the cluster as returned by the health API.
type OpenSearchHealth string

// Possible traffic light states OpenSearch health can have.
const (
	OpenSearchRedHealth     OpenSearchHealth = "red"
	OpenSearchYellowHealth  OpenSearchHealth = "yellow"
	OpenSearchGreenHealth   OpenSearchHealth = "green"
	OpenSearchUnknownHealth OpenSearchHealth = "unknown"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

type GeneralConfig struct {
	*ImageSpec `json:",inline,omitempty"`
	//+kubebuilder:default=9200
	HttpPort int32 `json:"httpPort,omitempty"`
	//+kubebuilder:validation:Enum=Opensearch;Op;OP;os;opensearch
	Vendor         string `json:"vendor,omitempty"`
	Version        string `json:"version,omitempty"`
	ServiceAccount string `json:"serviceAccount,omitempty"`
	ServiceName    string `json:"serviceName"`
	//+kubebuilder:default=true
	SetVMMaxMapCount *bool   `json:"setVMMaxMapCount,omitempty"`
	DefaultRepo      *string `json:"defaultRepo,omitempty"`
	// Extra items to add to the opensearch.yml
	AdditionalConfig map[string]string `json:"additionalConfig,omitempty"`
	// Adds support for annotations in services
	Annotations map[string]string `json:"annotations,omitempty"`
	// Drain data nodes controls whether to drain data nodes on rolling restart operations
	DrainDataNodes bool     `json:"drainDataNodes,omitempty"`
	PluginsList    []string `json:"pluginsList,omitempty"`
	Command        string   `json:"command,omitempty"`
	// Additional volumes to mount to all pods in the cluster
	AdditionalVolumes []AdditionalVolume `json:"additionalVolumes,omitempty"`
	Monitoring        MonitoringConfig   `json:"monitoring,omitempty"`
	// Opt-in, ingress-only NetworkPolicy for cluster pods. Default off.
	NetworkPolicy NetworkPolicyConfig `json:"networkPolicy,omitempty"`
	// Populate opensearch keystore before startup
	Keystore []KeystoreValue `json:"keystore,omitempty"`
	// Additional CA certificates (PEM) to trust in the JVM, for example for snapshot
	// repositories or plugin downloads behind a private CA. The image's default CAs stay trusted.
	TrustedCertificates  []TrustedCertificate `json:"trustedCertificates,omitempty"`
	SnapshotRepositories []SnapshotRepoConfig `json:"snapshotRepositories,omitempty"`
	// Set security context for the cluster pods
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	// Set security context for the cluster pods' container
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`
	HostAliases     []corev1.HostAlias      `json:"hostAliases,omitempty"`
	// Operator cluster URL. If set, the operator will use this URL to communicate with OpenSearch
	// instead of the default internal Kubernetes service DNS name.
	OperatorClusterURL *string `json:"operatorClusterURL,omitempty"`
	// gRPC API configuration for OpenSearch
	Grpc *GrpcConfig `json:"grpc,omitempty"`
	// HostNetwork enables host networking for all pods in the cluster.
	HostNetwork bool `json:"hostNetwork,omitempty"`
	// Set the retention policy for the cluster PVCs
	PersistentVolumeClaimRetentionPolicy *appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy `json:"persistentVolumeClaimRetentionPolicy,omitempty"`
	// OpenSearch installation directory inside the container. Defaults to /usr/share/opensearch if not set.
	OpenSearchHome string `json:"opensearchHome,omitempty"`
	// NodeAttributes derives OpenSearch node attributes (node.attr.*) from
	// Kubernetes node labels at runtime. For each entry the operator injects an
	// init container that reads the label off the node hosting the pod and
	// exposes its value to OpenSearch, enabling shard allocation awareness
	// (e.g. zone or rack awareness) without splitting topology into separate
	// node pools. The pods' ServiceAccount must be allowed to "get" nodes.
	NodeAttributes []NodeAttribute `json:"nodeAttributes,omitempty"`
}

// NodeAttribute maps a Kubernetes node label onto an OpenSearch node attribute
// so that shard allocation awareness can follow the cluster's physical topology.
type NodeAttribute struct {
	// Name is the OpenSearch node attribute, i.e. the suffix after "node.attr.".
	// For zone awareness configured with
	// cluster.routing.allocation.awareness.attributes: zone this is "zone",
	// yielding the node.attr.zone setting.
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`
	Name string `json:"name"`
	// NodeLabel is the Kubernetes node label whose value is copied into the
	// attribute, e.g. "topology.kubernetes.io/zone".
	//+kubebuilder:validation:Required
	NodeLabel string `json:"nodeLabel"`
}

type PdbConfig struct {
	Enable         bool                `json:"enable,omitempty"`
	MinAvailable   *intstr.IntOrString `json:"minAvailable,omitempty"`
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

type InitHelperConfig struct {
	*ImageSpec `json:",inline,omitempty"`
	Resources  corev1.ResourceRequirements `json:"resources,omitempty"`
	Version    *string                     `json:"version,omitempty"`
	// SecurityContext replaces the default security context of the init helper containers.
	// Note that the chown init container needs to run as root and the sysctl init container
	// needs to run privileged, so an override must provide equivalent permissions for those
	// containers to keep working.
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`
}

type ProbesConfig struct {
	Liveness  *ProbeConfig        `json:"liveness,omitempty"`
	Readiness *CommandProbeConfig `json:"readiness,omitempty"`
	Startup   *CommandProbeConfig `json:"startup,omitempty"`
}

type ProbeConfig struct {
	InitialDelaySeconds int32 `json:"initialDelaySeconds,omitempty"`
	PeriodSeconds       int32 `json:"periodSeconds,omitempty"`
	TimeoutSeconds      int32 `json:"timeoutSeconds,omitempty"`
	SuccessThreshold    int32 `json:"successThreshold,omitempty"`
	FailureThreshold    int32 `json:"failureThreshold,omitempty"`
}

type CommandProbeConfig struct {
	InitialDelaySeconds int32    `json:"initialDelaySeconds,omitempty"`
	PeriodSeconds       int32    `json:"periodSeconds,omitempty"`
	TimeoutSeconds      int32    `json:"timeoutSeconds,omitempty"`
	SuccessThreshold    int32    `json:"successThreshold,omitempty"`
	FailureThreshold    int32    `json:"failureThreshold,omitempty"`
	Command             []string `json:"command,omitempty"`
}

type NodePool struct {
	*ImageSpec                `json:",inline,omitempty"`
	Component                 string                            `json:"component"`
	Replicas                  int32                             `json:"replicas"`
	DiskSize                  resource.Quantity                 `json:"diskSize,omitempty"`
	Resources                 corev1.ResourceRequirements       `json:"resources,omitempty"`
	Jvm                       string                            `json:"jvm,omitempty"`
	Roles                     []string                          `json:"roles"`
	Tolerations               []corev1.Toleration               `json:"tolerations,omitempty"`
	NodeSelector              map[string]string                 `json:"nodeSelector,omitempty"`
	Affinity                  *corev1.Affinity                  `json:"affinity,omitempty"`
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	Persistence               *PersistenceConfig                `json:"persistence,omitempty"`
	Labels                    map[string]string                 `json:"labels,omitempty"`
	Annotations               map[string]string                 `json:"annotations,omitempty"`
	Env                       []corev1.EnvVar                   `json:"env,omitempty"`
	PriorityClassName         string                            `json:"priorityClassName,omitempty"`
	Pdb                       *PdbConfig                        `json:"pdb,omitempty"`
	Probes                    *ProbesConfig                     `json:"probes,omitempty"`
	// Extra items to add to the opensearch.yml for this nodepool (merged with general.additionalConfig)
	AdditionalConfig map[string]string `json:"additionalConfig,omitempty"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	SidecarContainers []corev1.Container `json:"sidecarContainers,omitempty"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	InitContainers []corev1.Container `json:"initContainers,omitempty"`
}

// PersistenceConfig defines options for data persistence
type PersistenceConfig struct {
	PersistenceSource `json:",inline"`
}

type PersistenceSource struct {
	PVC      *PVCSource                   `json:"pvc,omitempty"`
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`
	HostPath *corev1.HostPathVolumeSource `json:"hostPath,omitempty"`
}

type PVCSource struct {
	StorageClassName *string                             `json:"storageClass,omitempty"`
	AccessModes      []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty"`
	Annotations      map[string]string                   `json:"annotations,omitempty"`
	Labels           map[string]string                   `json:"labels,omitempty"`
}

// ConfMgmt defines which additional services will be deployed
type ConfMgmt struct {
	AutoScaler bool `json:"autoScaler,omitempty"`
	VerUpdate  bool `json:"VerUpdate,omitempty"`
	// +kubebuilder:default=true
	// +kubebuilder:validation:Required
	SmartScaler bool `json:"smartScaler"`
}

type MonitoringConfig struct {
	Enable               bool                       `json:"enable,omitempty"`
	MonitoringUserSecret string                     `json:"monitoringUserSecret,omitempty"`
	ScrapeInterval       string                     `json:"scrapeInterval,omitempty"`
	PluginURL            string                     `json:"pluginUrl,omitempty"`
	TLSConfig            *MonitoringConfigTLS       `json:"tlsConfig,omitempty"`
	Labels               map[string]string          `json:"labels,omitempty"`
	Relabelings          []monitoring.RelabelConfig `json:"relabelings,omitempty"`
	MetricRelabelings    []monitoring.RelabelConfig `json:"metricRelabelings,omitempty"`
}

type MonitoringConfigTLS struct {
	ServerName         string `json:"serverName,omitempty"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify,omitempty"`
}

// NetworkPolicyConfig controls an operator-managed, ingress-only NetworkPolicy
// for OpenSearch cluster pods. Egress is left unrestricted.
type NetworkPolicyConfig struct {
	// Enable operator-managed NetworkPolicy for this cluster. Default false.
	Enable bool `json:"enable,omitempty"`
	// Extra ingress peers in addition to the built-in intra-cluster / Dashboards / operator rules.
	ExtraIngress []networkingv1.NetworkPolicyPeer `json:"extraIngress,omitempty"`
}

type BootstrapConfig struct {
	Resources    corev1.ResourceRequirements `json:"resources,omitempty"`
	Tolerations  []corev1.Toleration         `json:"tolerations,omitempty"`
	NodeSelector map[string]string           `json:"nodeSelector,omitempty"`
	Affinity     *corev1.Affinity            `json:"affinity,omitempty"`
	Jvm          string                      `json:"jvm,omitempty"`
	Annotations  map[string]string           `json:"annotations,omitempty"`
	Labels       map[string]string           `json:"labels,omitempty"`
	PluginsList  []string                    `json:"pluginsList,omitempty"`
	Keystore     []KeystoreValue             `json:"keystore,omitempty"`
	// Additional CA certificates for the JVM truststore of the bootstrap pod. Defaults to general.trustedCertificates if not set.
	TrustedCertificates []TrustedCertificate `json:"trustedCertificates,omitempty"`
	Env                 []corev1.EnvVar      `json:"env,omitempty"`
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	InitContainers    []corev1.Container `json:"initContainers,omitempty"`
	HostAliases       []corev1.HostAlias `json:"hostAliases,omitempty"`
	DiskSize          resource.Quantity  `json:"diskSize,omitempty"`
	PriorityClassName string             `json:"priorityClassName,omitempty"`
	StorageClassName  *string            `json:"storageClass,omitempty"`
}

type DashboardsServiceSpec struct {
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +kubebuilder:default=ClusterIP
	Type                     corev1.ServiceType `json:"type,omitempty"`
	LoadBalancerSourceRanges []string           `json:"loadBalancerSourceRanges,omitempty"`
	Labels                   map[string]string  `json:"labels,omitempty"`
}

type DashboardsConfig struct {
	*ImageSpec `json:",inline,omitempty"`
	Enable     bool                        `json:"enable,omitempty"`
	Resources  corev1.ResourceRequirements `json:"resources,omitempty"`
	//+kubebuilder:default=1
	Replicas *int32               `json:"replicas,omitempty"`
	Tls      *DashboardsTlsConfig `json:"tls,omitempty"`
	Version  string               `json:"version,omitempty"`
	// Base Path for Opensearch Clusters running behind a reverse proxy
	BasePath string `json:"basePath,omitempty"`
	// Additional properties for opensearch_dashboards.yaml
	AdditionalConfig map[string]string `json:"additionalConfig,omitempty"`
	// Secret that contains fields username and password for dashboards to use to login to opensearch, must only be supplied if a custom securityconfig is provided
	OpensearchCredentialsSecret corev1.LocalObjectReference       `json:"opensearchCredentialsSecret,omitempty"`
	Env                         []corev1.EnvVar                   `json:"env,omitempty"`
	AdditionalVolumes           []AdditionalVolume                `json:"additionalVolumes,omitempty"`
	Tolerations                 []corev1.Toleration               `json:"tolerations,omitempty"`
	NodeSelector                map[string]string                 `json:"nodeSelector,omitempty"`
	Affinity                    *corev1.Affinity                  `json:"affinity,omitempty"`
	Labels                      map[string]string                 `json:"labels,omitempty"`
	Annotations                 map[string]string                 `json:"annotations,omitempty"`
	Service                     DashboardsServiceSpec             `json:"service,omitempty"`
	PluginsList                 []string                          `json:"pluginsList,omitempty"`
	HostAliases                 []corev1.HostAlias                `json:"hostAliases,omitempty"`
	TopologySpreadConstraints   []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	// Set security context for the dashboards pods
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`
	// Set security context for the dashboards pods' container
	SecurityContext   *corev1.SecurityContext `json:"securityContext,omitempty"`
	PriorityClassName string                  `json:"priorityClassName,omitempty"`
	// OpenSearch Dashboards installation directory inside the container. Defaults to /usr/share/opensearch-dashboards if not set.
	OpenSearchDashboardsHome string `json:"opensearchDashboardsHome,omitempty"`
	// Timings of the Dashboards probes. Fields left unset keep the operator defaults.
	Probes *DashboardsProbesConfig `json:"probes,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.startup) || !has(self.startup.successThreshold) || self.startup.successThreshold == 1",message="startup.successThreshold must be 1"
// +kubebuilder:validation:XValidation:rule="!has(self.liveness) || !has(self.liveness.successThreshold) || self.liveness.successThreshold == 1",message="liveness.successThreshold must be 1"
type DashboardsProbesConfig struct {
	Startup   *ProbeConfig `json:"startup,omitempty"`
	Liveness  *ProbeConfig `json:"liveness,omitempty"`
	Readiness *ProbeConfig `json:"readiness,omitempty"`
}

type DashboardsTlsConfig struct {
	// Enable HTTPS for Dashboards
	Enable bool `json:"enable,omitempty"`
	// Generate certificate, if false secret must be provided
	Generate bool `json:"generate,omitempty"`
	// Automatically rotate the generated certificate this many days before it expires, set to -1 to disable.
	// Only applies to operator-generated certificates. Expired or unparseable certificates are
	// always regenerated regardless of this setting.
	//+kubebuilder:default=30
	RotateDaysBeforeExpiry int `json:"rotateDaysBeforeExpiry,omitempty"`
	// TLS certificate configuration
	TlsCertificateConfig `json:",omitempty"`
}

// Security defines options for managing the opensearch-security plugin
type Security struct {
	Tls    *TlsConfig      `json:"tls,omitempty"`
	Config *SecurityConfig `json:"config,omitempty"`
}

// Configure tls usage for transport and http interface
type TlsConfig struct {
	Transport *TlsConfigTransport `json:"transport,omitempty"`
	Http      *TlsConfigHttp      `json:"http,omitempty"`
}

type TlsConfigTransport struct {
	// enabled controls if TLS should be enabled for the transport layer.
	//
	// If false: TLS is explicitly disabled for transport.
	//
	// If not set (default): TLS is enabled if transport configuration is provided, or if security.tls is set.
	//
	// If true: TLS is explicitly enabled. Transport configuration must be provided.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// If set to true the operator will generate a CA and certificates for the cluster to use, if false secrets with existing certificates must be supplied
	Generate bool `json:"generate,omitempty"`
	// Configure transport node certificate
	PerNode bool `json:"perNode,omitempty"`
	// Automatically rotate certificates this many days before they expire, set to -1 to disable.
	// Only applies to operator-generated certificates. Expired or unparseable certificates are
	// always regenerated regardless of this setting.
	//+kubebuilder:default=30
	RotateDaysBeforeExpiry int `json:"rotateDaysBeforeExpiry,omitempty"`
	//
	TlsCertificateConfig `json:",omitempty"`
	// Allowed Certificate DNs for nodes, only used when existing certificates are provided
	NodesDn []string `json:"nodesDn,omitempty"`
	// Deprecated: DNs of certificates that should have admin access. This field is deprecated and will be removed in a future version.
	// For OpenSearch 2.0.0+, use security.tls.http.adminDn instead.
	//+kubebuilder:deprecatedversion:warning="This field is deprecated and will be removed in a future version. Use security.tls.http.adminDn for OpenSearch 2.0.0+."
	AdminDn []string `json:"adminDn,omitempty"`
}

type TlsConfigHttp struct {
	// enabled controls if TLS should be enabled for the HTTP layer.
	//
	// If false: TLS is explicitly disabled for HTTP.
	//
	// If not set (default): TLS is enabled if HTTP configuration is provided, or if security.tls is set.
	//
	// If true: TLS is explicitly enabled. HTTP configuration must be provided.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// If set to true the operator will generate a CA and certificates for the cluster to use, if false secrets with existing certificates must be supplied
	Generate bool `json:"generate,omitempty"`
	// Custom FQDN to use for the HTTP certificate. If not set, the operator will use the default cluster DNS names.
	CustomFQDN *string `json:"customFQDN,omitempty"`
	// Automatically rotate certificates this many days before they expire, set to -1 to disable.
	// Only applies to operator-generated certificates. Expired or unparseable certificates are
	// always regenerated regardless of this setting.
	//+kubebuilder:default=30
	RotateDaysBeforeExpiry int `json:"rotateDaysBeforeExpiry,omitempty"`
	//
	TlsCertificateConfig `json:",omitempty"`
	// DNs of certificates that should have admin access, mainly used for securityconfig updates via securityadmin.sh, only used when existing certificates are provided
	AdminDn []string `json:"adminDn,omitempty"`
}

type TlsCertificateConfig struct {
	// Optional, name of a TLS secret that contains ca.crt, tls.key and tls.crt data. If ca.crt is in a different secret provide it via the caSecret field. For OpenSearch node certificates, tls.key must be an unencrypted PKCS#8 PEM private key ("BEGIN PRIVATE KEY"); the OpenSearch security plugin cannot load PKCS#1 ("BEGIN RSA PRIVATE KEY") or SEC1 ("BEGIN EC PRIVATE KEY") keys, which is what cert-manager issues by default unless privateKey.encoding: PKCS8 is set on the Certificate. Not required for Dashboards TLS.
	Secret corev1.LocalObjectReference `json:"secret,omitempty"`
	// Optional, secret that contains the ca certificate as ca.crt. If this and generate=true is set the existing CA cert from that secret is used to generate the node certs. In this case must contain ca.crt and ca.key fields
	CaSecret corev1.LocalObjectReference `json:"caSecret,omitempty"`
	// Duration controls the validity period of generated certificates (e.g. "8760h", "720h").
	//+kubebuilder:default:="8760h"
	Duration *metav1.Duration `json:"duration,omitempty"`
	// Enable hot reloading of OpenSearch node TLS certificates so nodes pick up renewed certificates without a restart. Requires OpenSearch >= 2.19.1. Defaults to true on OpenSearch 3.x and above. Not used for Dashboards TLS.
	EnableHotReload *bool `json:"enableHotReload,omitempty"`
}

// Reference to a secret
type TlsSecret struct {
	SecretName string  `json:"secretName"`
	Key        *string `json:"key,omitempty"`
}

type SecurityConfig struct {
	// Optional secret that contains the different yml files of the opensearch-security config (config.yml, internal_users.yml, ...).
	// When omitted the operator seeds the cluster with its bundled defaults.
	SecurityconfigSecret corev1.LocalObjectReference `json:"securityConfigSecret,omitempty"`
	// TLS Secret that contains a client certificate (tls.key, tls.crt, ca.crt) with admin rights in the opensearch cluster. Must be set if http certificates are provided by user and not generated. tls.key must be an unencrypted PKCS#8 PEM private key ("BEGIN PRIVATE KEY"); the OpenSearch security plugin (and securityadmin.sh) cannot load PKCS#1 or SEC1 keys.
	AdminSecret corev1.LocalObjectReference `json:"adminSecret,omitempty"`
	// Secret that contains fields username and password to be used by the operator to access the opensearch cluster for node draining. Must be set if custom securityconfig is provided.
	AdminCredentialsSecret corev1.LocalObjectReference `json:"adminCredentialsSecret,omitempty"`
	// Optional kubernetes.io/tls secret (tls.crt, tls.key, optional ca.crt) used by the operator's runtime REST client to authenticate to the OpenSearch HTTP API via mTLS instead of basic auth.
	// The certificate's DN must be mapped to a user/role with the necessary privileges in the OpenSearch security configuration (e.g. via plugins.security.authcz.admin_dn or a clientcert auth domain).
	// When set, the operator omits basic-auth credentials from outgoing requests. If ca.crt is present in the secret, it is used to verify the OpenSearch HTTP server certificate; otherwise TLS verification is skipped.
	OperatorClientCert corev1.LocalObjectReference `json:"operatorClientCert,omitempty"`
	// Optional. Overrides the TLS SNI / ServerName used when verifying the OpenSearch HTTP server certificate.
	// Defaults to the host portion of the cluster URL.
	OperatorClientServerName string                  `json:"operatorClientServerName,omitempty"`
	UpdateJob                SecurityUpdateJobConfig `json:"updateJob,omitempty"`
}

// Specific configs for the SecurityConfig update job
type SecurityUpdateJobConfig struct {
	Resources         corev1.ResourceRequirements `json:"resources,omitempty"`
	PriorityClassName string                      `json:"priorityClassName,omitempty"`
	Labels            map[string]string           `json:"labels,omitempty"`
	Tolerations       []corev1.Toleration         `json:"tolerations,omitempty"`
	NodeSelector      map[string]string           `json:"nodeSelector,omitempty"`
	Affinity          *corev1.Affinity            `json:"affinity,omitempty"`
}

type ImageSpec struct {
	Image            *string                       `json:"image,omitempty"`
	ImagePullPolicy  *corev1.PullPolicy            `json:"imagePullPolicy,omitempty"`
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="(has(self.secret)?1:0)+(has(self.configMap)?1:0)+(has(self.emptyDir)?1:0)+(has(self.csi)?1:0)+(has(self.persistentVolumeClaim)?1:0)+(has(self.projected)?1:0)+(has(self.nfs)?1:0)+(has(self.hostPath)?1:0) == 1",message="exactly one of secret, configMap, emptyDir, csi, persistentVolumeClaim, projected, nfs, hostPath must be set"
type AdditionalVolume struct {
	// Name to use for the volume. Required.
	Name string `json:"name"`
	// Path in the container to mount the volume at. Required.
	Path string `json:"path"`
	// SubPath of the referenced volume to mount.
	SubPath string `json:"subPath,omitempty"`
	// Secret to use populate the volume
	Secret *corev1.SecretVolumeSource `json:"secret,omitempty"`
	// ConfigMap to use to populate the volume
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`
	// EmptyDir to use to populate the volume
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`
	// CSI object to use to populate the volume
	CSI *corev1.CSIVolumeSource `json:"csi,omitempty"`
	// PersistentVolumeClaim object to use to populate the volume
	PersistentVolumeClaim *corev1.PersistentVolumeClaimVolumeSource `json:"persistentVolumeClaim,omitempty"`
	// Projected object to use to populate the volume
	Projected *corev1.ProjectedVolumeSource `json:"projected,omitempty"`
	// NFS object to use to populate the volume
	NFS *corev1.NFSVolumeSource `json:"nfs,omitempty"`
	// HostPath object to use to populate the volume
	HostPath *corev1.HostPathVolumeSource `json:"hostPath,omitempty"`
	// Whether to restart the pods on content change
	RestartPods bool `json:"restartPods,omitempty"`
}

type KeystoreValue struct {
	// Secret containing key value pairs
	Secret corev1.LocalObjectReference `json:"secret,omitempty"`
	// Key mappings from secret to keystore keys
	KeyMappings map[string]string `json:"keyMappings,omitempty"`
}

// TrustedCertificate references PEM encoded CA certificates in a Secret or ConfigMap.
// +kubebuilder:validation:XValidation:rule="(has(self.secret)?1:0)+(has(self.configMap)?1:0) == 1",message="exactly one of secret, configMap must be set"
type TrustedCertificate struct {
	// Secret containing the PEM encoded CA certificates
	Secret *TrustedCertificateSource `json:"secret,omitempty"`
	// ConfigMap containing the PEM encoded CA certificates
	ConfigMap *TrustedCertificateSource `json:"configMap,omitempty"`
}

type TrustedCertificateSource struct {
	// Name of the Secret or ConfigMap in the namespace of the cluster
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Key holding the PEM bundle. Every certificate of the bundle is imported. All keys are used if omitted.
	Key string `json:"key,omitempty"`
}

type SnapshotRepoConfig struct {
	Name     string            `json:"name"`
	Type     string            `json:"type"`
	Settings map[string]string `json:"settings,omitempty"`
}

// GrpcConfig defines gRPC API configuration for OpenSearch
type GrpcConfig struct {
	// Enable gRPC transport. When enabled, gRPC APIs will be available.
	Enable bool `json:"enable,omitempty"`
	// Port range for gRPC transport (e.g., "9400-9500"). If not specified, defaults to "9400-9500".
	Port string `json:"port,omitempty"`
	// Host addresses the gRPC server will bind to. If not specified, defaults to ["0.0.0.0"].
	Host []string `json:"host,omitempty"`
	// Bind host addresses for the gRPC server. Can be distinct from publish hosts.
	BindHost []string `json:"bindHost,omitempty"`
	// Publish hostnames or IPs for client connections.
	PublishHost []string `json:"publishHost,omitempty"`
	// Publish port number that this node uses to publish itself to peers for gRPC transport.
	PublishPort *int32 `json:"publishPort,omitempty"`
	// Number of Netty worker threads for the gRPC server. Controls concurrency and parallelism.
	NettyWorkerCount *int32 `json:"nettyWorkerCount,omitempty"`
	// Number of threads in the fork-join pool for processing gRPC service calls.
	NettyExecutorCount *int32 `json:"nettyExecutorCount,omitempty"`
	// Maximum number of simultaneous in-flight requests allowed per client connection.
	MaxConcurrentConnectionCalls *int32 `json:"maxConcurrentConnectionCalls,omitempty"`
	// Maximum age a connection can reach before being gracefully closed (e.g., "500ms", "2m").
	MaxConnectionAge string `json:"maxConnectionAge,omitempty"`
	// Maximum duration for which a connection can be idle before being closed (e.g., "2m").
	MaxConnectionIdle string `json:"maxConnectionIdle,omitempty"`
	// Amount of time to wait for keepalive ping acknowledgment before closing the connection (e.g., "1s").
	KeepaliveTimeout string `json:"keepaliveTimeout,omitempty"`
	// Maximum inbound message size for gRPC requests (e.g., "10mb", "10485760").
	MaxMsgSize string `json:"maxMsgSize,omitempty"`
}

// ClusterSpec defines the desired state of OpenSearchCluster
type ClusterSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file
	General GeneralConfig `json:"general,omitempty"`
	// +kubebuilder:default={smartScaler:true}
	ConfMgmt   ConfMgmt         `json:"confMgmt,omitempty"`
	Bootstrap  BootstrapConfig  `json:"bootstrap,omitempty"`
	Dashboards DashboardsConfig `json:"dashboards,omitempty"`
	Security   *Security        `json:"security,omitempty"`
	NodePools  []NodePool       `json:"nodePools"`
	InitHelper InitHelperConfig `json:"initHelper,omitempty"`
}

// ClusterStatus defines the observed state of Es
type ClusterStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// ObservedGeneration is the metadata.generation the controller has acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions holds the Ready, Progressing and Degraded conditions.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	Phase            string            `json:"phase,omitempty"`
	ComponentsStatus []ComponentStatus `json:"componentsStatus"`
	Version          string            `json:"version,omitempty"`
	Initialized      bool              `json:"initialized,omitempty"`
	// AvailableNodes is the number of available instances.
	AvailableNodes       int32            `json:"availableNodes,omitempty"`
	Health               OpenSearchHealth `json:"health,omitempty"`
	AdminSecretCreated   bool             `json:"adminsecretcreated,omitempty"`
	ContextSecretCreated bool             `json:"contextsecretcreated,omitempty"`
	// SecurityConfig records the securityconfig last applied to the cluster successfully, so that
	// later changes only re-apply the files that changed.
	SecurityConfig *SecurityConfigStatus `json:"securityConfig,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=os;opensearch
// Es is the Schema for the es API
// +kubebuilder:printcolumn:name="health",type="string",JSONPath=".status.health"
// +kubebuilder:printcolumn:name="nodes",type="integer",JSONPath=".status.availableNodes",description="Available nodes"
// +kubebuilder:printcolumn:name="version",type="string",JSONPath=".status.version",description="Opensearch version"
// +kubebuilder:printcolumn:name="phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="age",type="date",JSONPath=".metadata.creationTimestamp"
type OpenSearchCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterSpec   `json:"spec,omitempty"`
	Status ClusterStatus `json:"status,omitempty"`
}

type ComponentStatus struct {
	Component   string   `json:"component,omitempty"`
	Status      string   `json:"status,omitempty"`
	Description string   `json:"description,omitempty"`
	Conditions  []string `json:"conditions,omitempty"`
}

// SecurityConfigStatus records what the operator last applied to the security index successfully.
type SecurityConfigStatus struct {
	// Checksums of the securityconfig files last applied, keyed by file name. For internal_users.yml
	// the checksum covers the file as supplied (or bundled), without the operator-managed password hashes.
	AppliedChecksums map[string]string `json:"appliedChecksums,omitempty"`
	// Checksum of the operator-managed admin and Dashboards user password hashes last applied.
	// The Dashboards user is kibanaserver unless the credentials secret names another user.
	ManagedUsersChecksum string `json:"managedUsersChecksum,omitempty"`
	// Checksum of the last successful securityconfig update job recorded here.
	UpdateJobChecksum string `json:"updateJobChecksum,omitempty"`
}

// +kubebuilder:object:root=true
// EsList contains a list of Es
type OpenSearchClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OpenSearchCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&OpenSearchCluster{}, &OpenSearchClusterList{})
}

const (
	DefaultOpenSearchHome           = "/usr/share/opensearch"
	DefaultOpenSearchDashboardsHome = "/usr/share/opensearch-dashboards"
)

func (g GeneralConfig) GetOpenSearchHome() string {
	if g.OpenSearchHome != "" {
		return strings.TrimRight(g.OpenSearchHome, "/")
	}
	return DefaultOpenSearchHome
}

func (d DashboardsConfig) GetOpenSearchDashboardsHome() string {
	if d.OpenSearchDashboardsHome != "" {
		return strings.TrimRight(d.OpenSearchDashboardsHome, "/")
	}
	return DefaultOpenSearchDashboardsHome
}

func (s ImageSpec) GetImagePullPolicy() (_ corev1.PullPolicy) {
	if p := s.ImagePullPolicy; p != nil {
		return *p
	}
	return
}

func (s ImageSpec) GetImage() string {
	if s.Image == nil {
		return ""
	}
	return *s.Image
}

func (s *Security) GetConfig() *SecurityConfig {
	if s == nil {
		return nil
	}
	return s.Config
}

func (s *Security) GetTls() *TlsConfig {
	if s == nil {
		return nil
	}
	return s.Tls
}

func (sc *SecurityConfig) GetUpdateJob() SecurityUpdateJobConfig {
	if sc == nil {
		return SecurityUpdateJobConfig{}
	}
	return sc.UpdateJob
}
