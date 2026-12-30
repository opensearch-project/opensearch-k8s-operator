package util

import (
	"context"
	"crypto/sha1"
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	"k8s.io/utils/ptr"

	"github.com/go-logr/logr"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/services"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/patch"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kube-openapi/pkg/validation/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func CheckEquels(from_env *appsv1.StatefulSetSpec, from_crd *appsv1.StatefulSetSpec, text string) (int32, bool, error) {
	field_env := helpers.GetField(from_env, text)
	field_env_int_ptr, ok := field_env.(*int32)
	if !ok {
		err := errors.New(777, "something was worng")
		return *field_env_int_ptr, false, err
	}
	if field_env_int_ptr == nil {
		err := errors.New(777, "something was worng")
		return *field_env_int_ptr, false, err

	}
	field_crd := helpers.GetField(from_crd, "Replicas")
	field_crd_int_ptr, ok := field_crd.(*int32)
	if !ok {
		err := errors.New(777, "something was worng")
		return *field_crd_int_ptr, false, err
	}
	if field_crd_int_ptr == nil {
		err := errors.New(777, "something was worng")
		return *field_crd_int_ptr, false, err

	}

	if field_env_int_ptr != field_crd_int_ptr {
		return *field_crd_int_ptr, false, nil
	} else {
		return *field_crd_int_ptr, true, nil
	}
}

func ReadOrGenerateCaCert(pki tls.PKI, k8sClient k8s.K8sClient, instance *opensearchv1.OpenSearchCluster) (tls.Cert, error) {
	namespace := instance.Namespace
	clusterName := instance.Name
	secretName := clusterName + "-ca"
	logger := log.FromContext(k8sClient.Context())
	var ca tls.Cert
	caSecret, err := k8sClient.GetSecret(secretName, namespace)
	if err != nil {
		// Generate CA cert and put it into secret
		ca, err = pki.GenerateCA(clusterName)
		if err != nil {
			logger.Error(err, "Failed to create CA")
			return ca, err
		}
		caSecret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace}, Data: ca.SecretDataCA()}
		if err := ctrl.SetControllerReference(instance, &caSecret, k8sClient.Scheme()); err != nil {
			return ca, err
		}
		if _, err := k8sClient.CreateSecret(&caSecret); err != nil {
			logger.Error(err, "Failed to store CA in secret")
			return ca, err
		}
	} else {
		ca = pki.CAFromSecret(caSecret.Data)
	}
	return ca, nil
}

func CreateAdditionalVolumes(
	k8sClient k8s.K8sClient,
	namespace string,
	volumeConfigs []opensearchv1.AdditionalVolume,
) (
	retVolumes []corev1.Volume,
	retVolumeMounts []corev1.VolumeMount,
	retData []byte,
	returnErr error,
) {
	lg := log.FromContext(k8sClient.Context())
	var names []string
	namesIndex := map[string]int{}

	for i, volumeConfig := range volumeConfigs {
		readOnly := true
		if volumeConfig.ConfigMap != nil {
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: volumeConfig.ConfigMap,
				},
			})
		}
		if volumeConfig.Secret != nil {
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					Secret: volumeConfig.Secret,
				},
			})
		}
		if volumeConfig.EmptyDir != nil {
			readOnly = false
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: volumeConfig.EmptyDir,
				},
			})
		}
		if volumeConfig.CSI != nil {
			if volumeConfig.CSI.ReadOnly != nil {
				readOnly = *volumeConfig.CSI.ReadOnly
			}
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					CSI: volumeConfig.CSI,
				},
			})
		}
		if volumeConfig.PersistentVolumeClaim != nil {
			readOnly = volumeConfig.PersistentVolumeClaim.ReadOnly
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: volumeConfig.PersistentVolumeClaim,
				},
			})
		}
		if volumeConfig.Projected != nil {
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					Projected: volumeConfig.Projected,
				},
			})
		}
		if volumeConfig.NFS != nil {
			readOnly = volumeConfig.NFS.ReadOnly
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					NFS: volumeConfig.NFS,
				},
			})
		}
		if volumeConfig.HostPath != nil {
			readOnly = false
			retVolumes = append(retVolumes, corev1.Volume{
				Name: volumeConfig.Name,
				VolumeSource: corev1.VolumeSource{
					HostPath: volumeConfig.HostPath,
				},
			})
		}
		if volumeConfig.RestartPods {
			namesIndex[volumeConfig.Name] = i
			names = append(names, volumeConfig.Name)
		}

		subPath := ""
		// SubPaths are only supported for ConfigMaps, Secrets, CSI and Projected volumes
		if volumeConfig.ConfigMap != nil || volumeConfig.Secret != nil || volumeConfig.CSI != nil || volumeConfig.Projected != nil {
			subPath = strings.TrimSpace(volumeConfig.SubPath)
		}

		retVolumeMounts = append(retVolumeMounts, corev1.VolumeMount{
			Name:      volumeConfig.Name,
			ReadOnly:  readOnly,
			MountPath: volumeConfig.Path,
			SubPath:   subPath,
		})
	}
	sort.Strings(names)

	for _, name := range names {
		volumeConfig := volumeConfigs[namesIndex[name]]
		if volumeConfig.ConfigMap != nil {
			cm, err := k8sClient.GetConfigMap(volumeConfig.ConfigMap.Name, namespace)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					lg.V(1).Error(err, "failed to find configMap for additional volume")
					continue
				}
				returnErr = err
				return
			}
			data := cm.Data
			keys := make([]string, 0, len(data))
			for key := range data {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				retData = append(retData, []byte(data[key])...)
			}
		}

		if volumeConfig.Secret != nil {
			secret, err := k8sClient.GetSecret(volumeConfig.Secret.SecretName, namespace)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					lg.V(1).Error(err, "failed to find secret for additional volume")
					continue
				}
				returnErr = err
				return
			}
			data := secret.Data
			keys := make([]string, 0, len(data))
			for key := range data {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				retData = append(retData, data[key]...)
			}
		}
	}

	return
}

// TrustedCertificatesData returns the content of the Secrets and ConfigMaps referenced
// by trustedCertificates, so that changes to the CAs roll the pods. If an entry sets a
// key, only that key is used. Missing sources are skipped because the pods can't start
// without them anyway.
func TrustedCertificatesData(
	k8sClient k8s.K8sClient,
	namespace string,
	certs []opensearchv1.TrustedCertificate,
) ([]byte, error) {
	lg := log.FromContext(k8sClient.Context())
	var data []byte

	for _, cert := range certs {
		var values map[string][]byte
		var key string

		switch {
		case cert.Secret != nil:
			key = cert.Secret.Key
			secret, err := k8sClient.GetSecret(cert.Secret.Name, namespace)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					lg.V(1).Error(err, "failed to find secret for trusted certificates")
					continue
				}
				return nil, err
			}
			values = secret.Data
		case cert.ConfigMap != nil:
			key = cert.ConfigMap.Key
			cm, err := k8sClient.GetConfigMap(cert.ConfigMap.Name, namespace)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					lg.V(1).Error(err, "failed to find configMap for trusted certificates")
					continue
				}
				return nil, err
			}
			values = make(map[string][]byte, len(cm.Data)+len(cm.BinaryData))
			for k, v := range cm.Data {
				values[k] = []byte(v)
			}
			for k, v := range cm.BinaryData {
				values[k] = v
			}
		default:
			continue
		}

		if key != "" {
			data = append(data, values[key]...)
			continue
		}
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			data = append(data, values[k]...)
		}
	}

	return data, nil
}

func OpensearchClusterURL(cluster *opensearchv1.OpenSearchCluster) string {
	return helpers.ClusterURL(cluster)
}

func CreateClientForCluster(
	k8sClient k8s.K8sClient,
	ctx context.Context,
	cluster *opensearchv1.OpenSearchCluster,
	transport http.RoundTripper,
) (*services.OsClusterClient, error) {
	lg := log.FromContext(ctx)

	opts := []services.OsClusterClientOption{}
	username := ""
	password := ""

	tlsCfg, err := loadOperatorClientTLSConfig(k8sClient, cluster)
	if err != nil {
		lg.Error(err, "failed to load operator client TLS config")
		return nil, err
	}

	if tlsCfg != nil {
		// mTLS: authenticate via client cert, do not send basic-auth credentials.
		opts = append(opts, services.WithTLSConfig(tlsCfg))
	} else {
		username, password, err = helpers.UsernameAndPassword(k8sClient, cluster)
		if err != nil {
			lg.Error(err, "failed to fetch opensearch credentials")
			return nil, err
		}
	}

	if transport != nil {
		// Explicit transport overrides any TLS config we built.
		opts = append(opts, services.WithTransport(transport))
	}

	return services.NewOsClusterClient(
		OpensearchClusterURL(cluster),
		username,
		password,
		opts...,
	)
}

// CreateAdminCertClientForCluster creates an OpenSearch client that authenticates with the admin
// certificate, the same one securityadmin uses. The security plugin treats it as super admin, which
// is required to change reserved users such as admin and kibanaserver through the REST API.
func CreateAdminCertClientForCluster(
	k8sClient k8s.K8sClient,
	cluster *opensearchv1.OpenSearchCluster,
	adminCertSecretName string,
	caSecretName string,
	transport http.RoundTripper,
) (*services.OsClusterClient, error) {
	if transport != nil {
		return services.NewOsClusterClient(OpensearchClusterURL(cluster), "", "", services.WithTransport(transport))
	}

	tlsCfg, err := loadAdminCertTLSConfig(k8sClient, cluster.Namespace, adminCertSecretName, caSecretName)
	if err != nil {
		return nil, err
	}
	return services.NewOsClusterClient(OpensearchClusterURL(cluster), "", "", services.WithTLSConfig(tlsCfg))
}

// loadAdminCertTLSConfig returns a TLS config that presents the admin certificate. The server
// certificate is verified against the CA but, like securityadmin -nhnv, not against the host name,
// because user-provided HTTP certificates need not include the cluster service name.
func loadAdminCertTLSConfig(k8sClient k8s.K8sClient, namespace, adminCertSecretName, caSecretName string) (*cryptotls.Config, error) {
	secret, err := k8sClient.GetSecret(adminCertSecretName, namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get admin cert secret %s/%s: %w", namespace, adminCertSecretName, err)
	}
	cert, err := cryptotls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, fmt.Errorf("invalid admin cert in secret %s/%s: %w", namespace, adminCertSecretName, err)
	}

	caPEM := secret.Data[corev1.ServiceAccountRootCAKey]
	caSource := adminCertSecretName
	if caSecretName != "" {
		caSecret, err := k8sClient.GetSecret(caSecretName, namespace)
		if err != nil {
			return nil, fmt.Errorf("failed to get CA secret %s/%s: %w", namespace, caSecretName, err)
		}
		caPEM = caSecret.Data[corev1.ServiceAccountRootCAKey]
		caSource = caSecretName
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("secret %s/%s contains no valid %q", namespace, caSource, corev1.ServiceAccountRootCAKey)
	}

	return &cryptotls.Config{
		Certificates: []cryptotls.Certificate{cert},
		// The default verification also checks the host name; VerifyConnection checks the chain only.
		InsecureSkipVerify: true,
		VerifyConnection: func(state cryptotls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return fmt.Errorf("server presented no certificate")
			}
			opts := x509.VerifyOptions{
				Roots:         roots,
				Intermediates: x509.NewCertPool(),
				KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
			}
			for _, intermediate := range state.PeerCertificates[1:] {
				opts.Intermediates.AddCert(intermediate)
			}
			_, err := state.PeerCertificates[0].Verify(opts)
			return err
		},
	}, nil
}

// loadOperatorClientTLSConfig returns a TLS config configured with a client
// certificate (and optional CA bundle) loaded from the secret referenced by
// cluster.Spec.Security.Config.OperatorClientCert. Returns nil, nil when no
// such secret is configured.
func loadOperatorClientTLSConfig(k8sClient k8s.K8sClient, cluster *opensearchv1.OpenSearchCluster) (*cryptotls.Config, error) {
	if cluster.Spec.Security == nil ||
		cluster.Spec.Security.Config == nil ||
		cluster.Spec.Security.Config.OperatorClientCert.Name == "" {
		return nil, nil
	}

	secretName := cluster.Spec.Security.Config.OperatorClientCert.Name
	secret, err := k8sClient.GetSecret(secretName, cluster.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get operator client cert secret %s/%s: %w", cluster.Namespace, secretName, err)
	}

	certPEM, ok := secret.Data[corev1.TLSCertKey]
	if !ok || len(certPEM) == 0 {
		return nil, fmt.Errorf("operator client cert secret %s/%s is missing %q", cluster.Namespace, secretName, corev1.TLSCertKey)
	}
	keyPEM, ok := secret.Data[corev1.TLSPrivateKeyKey]
	if !ok || len(keyPEM) == 0 {
		return nil, fmt.Errorf("operator client cert secret %s/%s is missing %q", cluster.Namespace, secretName, corev1.TLSPrivateKeyKey)
	}

	cert, err := cryptotls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid operator client cert in secret %s/%s: %w", cluster.Namespace, secretName, err)
	}

	tlsCfg := &cryptotls.Config{
		Certificates: []cryptotls.Certificate{cert},
	}

	if name := cluster.Spec.Security.Config.OperatorClientServerName; name != "" {
		tlsCfg.ServerName = name
	}

	if caPEM, ok := secret.Data[corev1.ServiceAccountRootCAKey]; ok && len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("operator client cert secret %s/%s contains an invalid %q", cluster.Namespace, secretName, corev1.ServiceAccountRootCAKey)
		}
		tlsCfg.RootCAs = pool
	} else {
		// No CA provided: preserve historical behavior of skipping verification.
		tlsCfg.InsecureSkipVerify = true
	}

	return tlsCfg, nil
}

func FetchOpensearchCluster(
	k8sClient k8s.K8sClient,
	ctx context.Context,
	ref types.NamespacedName,
) (*opensearchv1.OpenSearchCluster, error) {
	cluster, err := k8sClient.GetOpenSearchCluster(ref.Name, ref.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &cluster, nil
}

// Generates a checksum of binary data using the SHA1 algorithm.
func GetSha1Sum(data []byte) (string, error) {
	hasher := sha1.New()
	_, err := hasher.Write(data)
	if err != nil {
		return "", err
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func DataNodesCount(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) int32 {
	count := int32(0)
	for _, nodePool := range cr.Spec.NodePools {
		if helpers.HasDataRole(&nodePool) {
			sts, err := k8sClient.GetStatefulSet(builders.StsName(cr, &nodePool), cr.Namespace)
			if err == nil {
				count = count + ptr.Deref(sts.Spec.Replicas, 1)
			}
		}
	}
	return count
}

// GetClusterHealth returns the health of OpenSearch cluster
func GetClusterHealth(k8sClient k8s.K8sClient, ctx context.Context, cluster *opensearchv1.OpenSearchCluster, transport http.RoundTripper, lg logr.Logger) (opensearchv1.OpenSearchHealth, responses.ClusterHealthResponse) {
	healthResponse := responses.ClusterHealthResponse{}
	osClient, err := CreateClientForCluster(k8sClient, ctx, cluster, transport)
	if err != nil {
		lg.V(1).Info(fmt.Sprintf("Failed to create OS client while checking cluster health: %v", err))
		return opensearchv1.OpenSearchUnknownHealth, healthResponse
	}

	healthResponse, err = osClient.GetClusterHealth()
	if err != nil {
		lg.Error(err, "Failed to get OpenSearch health status")
		return opensearchv1.OpenSearchUnknownHealth, healthResponse
	}

	return opensearchv1.OpenSearchHealth(healthResponse.Status), healthResponse
}

// ClusterHasAllMasters reports whether every expected cluster-manager pod has joined the OpenSearch cluster according to _cat/nodes.
func ClusterHasAllMasters(k8sClient k8s.K8sClient, ctx context.Context, cluster *opensearchv1.OpenSearchCluster, transport http.RoundTripper, lg logr.Logger) bool {
	osClient, err := CreateClientForCluster(k8sClient, ctx, cluster, transport)
	if err != nil {
		lg.V(1).Info(fmt.Sprintf("Failed to create OS client while checking cluster membership: %v", err))
		return false
	}

	nodes, err := osClient.CatNodes()
	if err != nil {
		lg.V(1).Info(fmt.Sprintf("Failed to list OpenSearch nodes while checking cluster membership: %v", err))
		return false
	}

	return AllMastersJoinedCluster(nodes, builders.ExpectedMasterNodeNames(cluster))
}

// AllMastersJoinedCluster reports whether every expected node name is present in the listed OpenSearch nodes.
func AllMastersJoinedCluster(nodes []responses.CatNodesResponse, expected []string) bool {
	joined := map[string]bool{}
	for _, n := range nodes {
		joined[n.Name] = true
	}
	for _, name := range expected {
		if !joined[name] {
			return false
		}
	}
	return len(expected) > 0
}

// GetAvailableOpenSearchNodes returns the sum of ready pods for all node pools
func GetAvailableOpenSearchNodes(k8sClient k8s.K8sClient, ctx context.Context, cluster *opensearchv1.OpenSearchCluster, lg logr.Logger) int32 {
	clusterName := cluster.Name
	clusterNamespace := cluster.Namespace

	previousAvailableNodes := cluster.Status.AvailableNodes
	var availableNodes int32

	for _, nodePool := range cluster.Spec.NodePools {
		var sts *appsv1.StatefulSet
		var err error

		sts, err = helpers.GetSTSForNodePool(k8sClient, nodePool, clusterName, clusterNamespace)
		if err != nil {
			lg.V(1).Info(fmt.Sprintf("Failed to get statefulsets for nodepool %s: %v", nodePool.Component, err))
			return previousAvailableNodes
		}

		if sts != nil {
			readyReplicas, err := helpers.ReadyReplicasForNodePool(k8sClient, cluster, &nodePool)
			if err != nil {
				lg.V(1).Info(fmt.Sprintf("Failed to count ready pods for nodepool %s: %v", nodePool.Component, err))
				return previousAvailableNodes
			}
			sts.Status.ReadyReplicas = readyReplicas
			availableNodes += sts.Status.ReadyReplicas
		}
	}

	return availableNodes
}

// PodSpecChanged checks if any meaningful pod spec fields have changed
func PodSpecChanged(existing, desired *corev1.Pod) bool {
	existingSpec := existing.Spec
	desiredSpec := desired.Spec

	sanitizeBootstrapPodSpec(&existingSpec)
	sanitizeBootstrapPodSpec(&desiredSpec)

	return !apiequality.Semantic.DeepEqual(existingSpec, desiredSpec)
}

// BootstrapPodNeedsRecreation reports whether the operator's desired bootstrap
// pod spec has changed since the pod was last applied. Live spec mutations from
// admission controllers (LimitRange, mutating webhooks) are ignored by comparing
// against the last-applied annotation rather than the live pod spec. Pods
// without a last-applied annotation are left running to avoid recreate loops.
func BootstrapPodNeedsRecreation(existing, desired *corev1.Pod) bool {
	original, err := patch.DefaultAnnotator.GetOriginalConfiguration(existing)
	if err != nil || len(original) == 0 {
		return false
	}

	lastApplied := &corev1.Pod{}
	if err := json.Unmarshal(original, lastApplied); err != nil {
		return false
	}

	return PodSpecChanged(lastApplied, desired)
}

func sanitizeBootstrapPodSpec(spec *corev1.PodSpec) {
	spec.NodeName = ""
	spec.Tolerations = removeDefaultNodeLifecycleTolerations(spec.Tolerations)
}

func removeDefaultNodeLifecycleTolerations(tolerations []corev1.Toleration) []corev1.Toleration {
	if len(tolerations) == 0 {
		return tolerations
	}

	filtered := make([]corev1.Toleration, 0, len(tolerations))
	for _, tol := range tolerations {
		if isDefaultNodeLifecycleToleration(tol) {
			continue
		}
		filtered = append(filtered, tol)
	}
	return filtered
}

func isDefaultNodeLifecycleToleration(t corev1.Toleration) bool {
	if t.Operator != corev1.TolerationOpExists || t.Effect != corev1.TaintEffectNoExecute {
		return false
	}

	if t.TolerationSeconds == nil || *t.TolerationSeconds != 300 {
		return false
	}

	return t.Key == "node.kubernetes.io/not-ready" || t.Key == "node.kubernetes.io/unreachable"
}

// CleanStaleExclusionList removes from the cluster exclude list any node whose pod has already
// been restarted (updated revision) or no longer exists. Call this when DrainDataNodes or
// SmartScaler use the exclude list, so that a failed RemoveExcludeNodeHost (e.g. connection
// refused after DeletePod) gets retried and does not leave nodes permanently excluded.
//
// Skips cleanup while the scaler has a node in Excluded/Drained — isPodStale treats an
// up-to-date existing pod as stale, which would strip the live drain exclusion.
func CleanStaleExclusionList(k8sClient k8s.K8sClient, instance *opensearchv1.OpenSearchCluster, osClient *services.OsClusterClient, logger logr.Logger) (ctrl.Result, error) {
	if scalerHasExcludeOrDrainInProgress(instance) {
		logger.V(1).Info("Skipping stale exclusion cleanup; scaler drain in progress")
		return ctrl.Result{}, nil
	}
	excluded, err := services.GetExcludedNodeNames(osClient)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(excluded) == 0 {
		return ctrl.Result{}, nil
	}
	for _, name := range excluded {
		stale, err := isPodStale(k8sClient, instance, name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !stale {
			continue
		}
		logger.Info("Removing stale allocation exclusion (pod already restarted or gone)", "node", name)
		ok, err := services.RemoveExcludeNodeHost(osClient, logger, name)
		if err != nil || !ok {
			logger.Error(err, "Failed to remove stale exclusion, will retry", "node", name)
			return ctrl.Result{Requeue: true, RequeueAfter: 10 * time.Second}, nil
		}
	}
	return ctrl.Result{}, nil
}

// scalerHasExcludeOrDrainInProgress reports whether any Scaler component status is
// Excluded or Drained (active smart scale-down).
func scalerHasExcludeOrDrainInProgress(instance *opensearchv1.OpenSearchCluster) bool {
	for _, cs := range instance.Status.ComponentsStatus {
		if cs.Component != "Scaler" {
			continue
		}
		if cs.Status == "Excluded" || cs.Status == "Drained" {
			return true
		}
	}
	return false
}

// stsOwnsPod reports whether podName is one of sts's replicas.
func stsOwnsPod(sts appsv1.StatefulSet, podName string) bool {
	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	for ord := int32(0); ord < replicas; ord++ {
		if helpers.ReplicaHostName(sts, ord) == podName {
			return true
		}
	}
	return false
}

// isPodStale returns true if the named pod should no longer be in the exclude list:
// the pod does not exist, or it belongs to our cluster and has the updated revision (already restarted).
func isPodStale(k8sClient k8s.K8sClient, instance *opensearchv1.OpenSearchCluster, podName string) (bool, error) {
	pod, err := k8sClient.GetPod(podName, instance.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	for i := range instance.Spec.NodePools {
		np := instance.Spec.NodePools[i]
		sts, err := k8sClient.GetStatefulSet(builders.StsName(instance, &np), instance.Namespace)
		if err != nil {
			return false, err
		}
		if stsOwnsPod(sts, podName) {
			rev, ok := pod.Labels["controller-revision-hash"]
			if !ok {
				return false, fmt.Errorf("pod %s has no controller-revision-hash label", podName)
			}
			// A revision match means this pod already restarted in place - safe to clean
			// up its exclusion. Doesn't apply to a removed nodePool (see below): that
			// StatefulSet never restarts, so its revision matches from the start.
			return rev == sts.Status.UpdateRevision, nil
		}
	}

	// The nodePool may have been renamed (removed from spec.NodePools, replaced by a
	// new one). Its StatefulSet is still being drained and removed by the Scaler's
	// removeStatefulSet, which owns the node's exclusion until that finishes - never
	// treat it as stale. Only a pod with no owning StatefulSet at all is stale.
	stsList, err := k8sClient.ListStatefulSets(client.InNamespace(instance.Namespace),
		client.MatchingLabels{helpers.ClusterLabel: instance.Name})
	if err != nil {
		return false, err
	}
	for i := range stsList.Items {
		if stsOwnsPod(stsList.Items[i], podName) {
			return false, nil
		}
	}
	return true, nil
}
