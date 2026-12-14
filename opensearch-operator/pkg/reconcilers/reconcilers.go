package reconcilers

import (
	"fmt"
	"net/http"

	"k8s.io/client-go/tools/record"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	opensearchPending             = "OpensearchPending"
	opensearchError               = "OpensearchError"
	opensearchAPIError            = "OpensearchAPIError"
	opensearchRefMismatch         = "OpensearchRefMismatch"
	opensearchAPIUpdated          = "OpensearchAPIUpdated"
	opensearchAPIUnchanged        = "OpensearchAPIUnchanged"
	opensearchCustomResourceError = "OpensearchCustomResourceError"
	passwordError                 = "PasswordError"
	statusError                   = "StatusUpdateError"
)

type ComponentReconciler func() (reconcile.Result, error)

type NamedComponentReconciler struct {
	Name string
	Func ComponentReconciler
}

type ReconcilerOptions struct {
	osClientTransport http.RoundTripper
	updateStatus      *bool
}

type ReconcilerOption func(*ReconcilerOptions)

func (o *ReconcilerOptions) apply(opts ...ReconcilerOption) {
	for _, op := range opts {
		op(o)
	}
}

func WithOSClientTransport(transport http.RoundTripper) ReconcilerOption {
	return func(o *ReconcilerOptions) {
		o.osClientTransport = transport
	}
}

func WithUpdateStatus(update bool) ReconcilerOption {
	return func(o *ReconcilerOptions) {
		o.updateStatus = &update
	}
}

type ReconcilerContext struct {
	Volumes        []corev1.Volume
	VolumeMounts   []corev1.VolumeMount
	NodePoolHashes []NodePoolHash
	// CertHashData holds markers for renewed TLS certificates. They are folded
	// into each node pool's config hash so that a certificate renewal changes
	// the pod templates and triggers the rolling-restart machinery, without
	// being written to opensearch.yml.
	CertHashData     []string
	DashboardsConfig map[string]string
	OpenSearchConfig map[string]string
	recorder         record.EventRecorder
	instance         *opensearchv1.OpenSearchCluster
}

type NodePoolHash struct {
	Component  string
	ConfigHash string
	// Volumes and mounts from the nodepool's additionalVolumes. They are kept
	// out of ReconcilerContext.Volumes so they only reach this pool's pods.
	Volumes      []corev1.Volume
	VolumeMounts []corev1.VolumeMount
}

func NewReconcilerContext(recorder record.EventRecorder, instance *opensearchv1.OpenSearchCluster, nodepools []opensearchv1.NodePool) ReconcilerContext {
	var nodePoolHashes []NodePoolHash
	for _, nodepool := range nodepools {
		nodePoolHashes = append(nodePoolHashes, NodePoolHash{
			Component: nodepool.Component,
		})
	}
	return ReconcilerContext{
		NodePoolHashes:   nodePoolHashes,
		OpenSearchConfig: make(map[string]string),
		DashboardsConfig: make(map[string]string),
		recorder:         recorder,
		instance:         instance,
	}
}

func (c *ReconcilerContext) AddConfig(key string, value string) {
	_, exists := c.OpenSearchConfig[key]
	if exists {
		fmt.Printf("Warning: Config key '%s' already exists. Will be overwritten\n", key)
		c.recorder.Eventf(c.instance, "Warning", "ConfigDuplicateKey", "Config key '%s' already exists in opensearch config. Will be overwritten", key)
	}
	c.OpenSearchConfig[key] = value
}

func (c *ReconcilerContext) AddDashboardsConfig(key string, value string) {
	_, exists := c.DashboardsConfig[key]
	if exists {
		fmt.Printf("Warning: Dashboards Config key '%s' already exists. Will be overwritten\n", key)
		c.recorder.Eventf(c.instance, "Warning", "ConfigDuplicateKey", "Config key '%s' already exists in dashboards config. Will be overwritten", key)
	}
	c.DashboardsConfig[key] = value
}

// fetchNodePoolHash gets the hash of the config for a specific node pool
func (c *ReconcilerContext) fetchNodePoolHash(name string) (bool, NodePoolHash) {
	for _, config := range c.NodePoolHashes {
		if config.Component == name {
			return true, config
		}
	}
	return false, NodePoolHash{}
}

// replaceNodePoolHash updates the hash of the config for a specific node pool
func (c *ReconcilerContext) replaceNodePoolHash(newConfig NodePoolHash) {
	var configs []NodePoolHash
	for _, config := range c.NodePoolHashes {
		if config.Component == newConfig.Component {
			configs = append(configs, newConfig)
		} else {
			configs = append(configs, config)
		}
	}
	c.NodePoolHashes = configs
}

func applyComponentStatus(components *[]opensearchv1.ComponentStatus, status opensearchv1.ComponentStatus) {
	for idx, value := range *components {
		if value.Component == status.Component {
			(*components)[idx] = status
			return
		}
	}
	*components = append(*components, status)
}

func UpdateComponentStatus(
	k8sClient k8s.K8sClient,
	cluster *opensearchv1.OpenSearchCluster,
	status *opensearchv1.ComponentStatus,
) error {
	if status != nil {
		err := k8sClient.UpdateOpenSearchClusterStatus(client.ObjectKeyFromObject(cluster), func(instance *opensearchv1.OpenSearchCluster) {
			applyComponentStatus(&instance.Status.ComponentsStatus, *status)
		})
		if err != nil {
			return err
		}
		// Keep the reconciler's in-memory copy in sync so mid-reconcile reads see what was just persisted.
		applyComponentStatus(&cluster.Status.ComponentsStatus, *status)
	}
	return nil
}
