package reconcilers

import (
	"context"
	"strings"

	"github.com/goccy/go-yaml"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/mocks/github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
)

func newConfigurationReconciler(
	client *k8s.MockK8sClient,
	recorder record.EventRecorder,
	reconcilerContext *ReconcilerContext,
	instance *opensearchv1.OpenSearchCluster,
) *ConfigurationReconciler {
	return &ConfigurationReconciler{
		client:            client,
		reconcilerContext: reconcilerContext,
		recorder:          recorder,
		instance:          instance,
	}
}

var _ = Describe("Configuration Controller", func() {
	// Define utility constants for object names and testing timeouts/durations and intervals.
	const (
		clusterName = "configuration-test"
	)

	Context("When Reconciling the configuration controller with no configuration snippets", func() {
		It("should not create a configmap ", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When TLS certificates have been renewed", func() {
		It("should change the node pool config hash so that pods are restarted", func() {
			buildSpec := func() opensearchv1.OpenSearchCluster {
				return opensearchv1.OpenSearchCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      clusterName,
						Namespace: clusterName,
						UID:       "dummyuid",
					},
					Spec: opensearchv1.ClusterSpec{
						General:   opensearchv1.GeneralConfig{},
						NodePools: []opensearchv1.NodePool{{Component: "test", Roles: []string{"master", "data"}}},
					},
				}
			}

			reconcileHash := func(certHashData []string) string {
				mockClient := k8s.NewMockK8sClient(GinkgoT())
				mockClient.EXPECT().Scheme().Return(scheme.Scheme)
				mockClient.EXPECT().Context().Return(context.Background())
				mockClient.On("CreateConfigMap", mock.Anything).Return(&ctrl.Result{}, nil)

				spec := buildSpec()
				reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)
				reconcilerContext.CertHashData = certHashData
				underTest := newConfigurationReconciler(
					mockClient,
					&helpers.MockEventRecorder{},
					&reconcilerContext,
					&spec,
				)
				reconcilerContext.AddConfig("foo", "bar")
				_, err := underTest.Reconcile()
				Expect(err).ToNot(HaveOccurred())

				found, hash := reconcilerContext.fetchNodePoolHash("test")
				Expect(found).To(BeTrue())
				return hash.ConfigHash
			}

			hashWithoutRenewal := reconcileHash(nil)
			hashWithRenewal := reconcileHash([]string{"transport-certs:2027-01-01T00:00:00Z"})
			Expect(hashWithoutRenewal).ToNot(BeEmpty())
			Expect(hashWithRenewal).ToNot(Equal(hashWithoutRenewal))
		})
	})

	Context("When Reconciling the configuration controller with some configuration snippets", func() {
		It("should create a configmap ", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			reconcilerContext.AddConfig("foo", "bar")
			reconcilerContext.AddConfig("bar", "something")
			reconcilerContext.AddConfig("bar", "baz")
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())

			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			// YAML library may format differently, so check for key-value pairs more flexibly
			Expect(strings.Contains(data, "foo:") || strings.Contains(data, "foo :")).To(BeTrue())
			Expect(strings.Contains(data, "bar:") || strings.Contains(data, "bar :")).To(BeTrue())
			Expect(strings.Contains(data, "baz")).To(BeTrue())
		})
	})

	Context("When Reconciling with transport TLS enabled but HTTP TLS disabled", func() {
		It("should configure the security plugin instead of disabling it", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			httpTlsDisabled := false
			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{Version: "2.19.4"},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{Generate: true},
							Http:      &opensearchv1.TlsConfigHttp{Enabled: &httpTlsDisabled},
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles:     []string{"master", "data"},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			mockClient.On("CreateConfigMap", mock.Anything).Return(&ctrl.Result{}, nil)

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)
			reconcilerContext.AddConfig("foo", "bar")

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(reconcilerContext.OpenSearchConfig).ToNot(HaveKey("plugins.security.disabled"))
			Expect(reconcilerContext.OpenSearchConfig).To(HaveKeyWithValue("plugins.security.audit.type", "internal_opensearch"))
		})
	})

	Context("When Reconciling with General.Grpc enabled", func() {
		It("should render valid gRPC settings in opensearch.yml", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Grpc: &opensearchv1.GrpcConfig{
							Enable: true,
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			// In the real reconcile chain earlier reconcilers (e.g. TLS) always
			// populate the context; an empty context short-circuits Reconcile.
			reconcilerContext.AddConfig("foo", "bar")
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())

			var parsed map[string]interface{}
			Expect(yaml.Unmarshal([]byte(data), &parsed)).To(Succeed())
			// types must be a real YAML list, not a quoted "[transport-grpc]" string
			Expect(parsed["aux.transport.types"]).To(Equal([]interface{}{"transport-grpc"}))
			// port must be the plain range without embedded quotes
			Expect(parsed["aux.transport.transport-grpc.port"]).To(Equal("9400-9500"))
		})
	})

	Context("When Reconciling with General.AdditionalConfig", func() {
		It("should create a shared configmap", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"general.config": "general-value",
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			Expect(createdConfigMap.Name).To(Equal(clusterName + "-config"))
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			Expect(strings.Contains(data, "general.config:")).To(BeTrue())
			Expect(strings.Contains(data, "general-value")).To(BeTrue())
			Expect(data).ToNot(ContainSubstring("plugins.security.disabled"))
		})

		It("should not write plugins.security.* settings when security is not configured", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"general.config": "general-value",
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles:     []string{"master", "data"},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			Expect(createdConfigMap.Data["opensearch.yml"]).ToNot(ContainSubstring("plugins.security"))
			for key := range reconcilerContext.OpenSearchConfig {
				Expect(key).ToNot(HavePrefix("plugins.security."))
			}
		})
	})

	Context("When Reconciling with General.NodeAttributes", func() {
		It("should add node.attr.* settings backed by env var placeholders", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						NodeAttributes: []opensearchv1.NodeAttribute{
							{Name: "zone", NodeLabel: "topology.kubernetes.io/zone"},
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles:     []string{"master", "data"},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data := createdConfigMap.Data["opensearch.yml"]
			Expect(data).To(ContainSubstring("node.attr.zone:"))
			Expect(data).To(ContainSubstring("${" + helpers.NodeAttributeEnvVar("zone") + "}"))
		})
	})

	Context("When Reconciling with NodePool.AdditionalConfig", func() {
		It("should create both shared and per-nodepool configmaps with merged config", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"general.config": "general-value",
							"shared.config":  "shared-value",
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Roles: []string{
								"master",
								"data",
							},
						},
						{
							Component: "nodes",
							Roles: []string{
								"data",
							},
							AdditionalConfig: map[string]string{
								"nodepool.config": "nodepool-value",
								"shared.config":   "nodepool-override",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMaps []*corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMaps = append(createdConfigMaps, cm)
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			// Should create shared configmap + per-nodepool configmap for nodes (2 total)
			// Masters nodepool doesn't have AdditionalConfig, so no per-nodepool configmap for it
			Expect(len(createdConfigMaps)).To(Equal(2))

			// Find shared and nodes configmaps
			var sharedCm *corev1.ConfigMap
			var nodesCm *corev1.ConfigMap
			for _, cm := range createdConfigMaps {
				switch cm.Name {
				case clusterName + "-config":
					sharedCm = cm
				case clusterName + "-nodes-config":
					nodesCm = cm
				}
			}

			// Shared configmap should have general config (for bootstrap and security update jobs)
			Expect(sharedCm).ToNot(BeNil())
			sharedData := sharedCm.Data["opensearch.yml"]
			Expect(strings.Contains(sharedData, "general.config:")).To(BeTrue())
			Expect(strings.Contains(sharedData, "general-value")).To(BeTrue())
			Expect(strings.Contains(sharedData, "shared.config:")).To(BeTrue())
			Expect(strings.Contains(sharedData, "shared-value")).To(BeTrue())

			// Nodes should have merged config (nodepool overrides general)
			Expect(nodesCm).ToNot(BeNil())
			nodesData := nodesCm.Data["opensearch.yml"]
			Expect(strings.Contains(nodesData, "general.config:")).To(BeTrue())
			Expect(strings.Contains(nodesData, "general-value")).To(BeTrue())
			Expect(strings.Contains(nodesData, "nodepool.config:")).To(BeTrue())
			Expect(strings.Contains(nodesData, "nodepool-value")).To(BeTrue())
			Expect(strings.Contains(nodesData, "shared.config:")).To(BeTrue())
			Expect(strings.Contains(nodesData, "nodepool-override")).To(BeTrue())

			// Verify shared configmap volume is added to reconcilerContext
			Expect(reconcilerContext.Volumes).ToNot(BeEmpty())
			var hasConfigVolume bool
			for _, vol := range reconcilerContext.Volumes {
				if vol.Name == "config" && vol.ConfigMap != nil && vol.ConfigMap.Name == clusterName+"-config" {
					hasConfigVolume = true
					break
				}
			}
			Expect(hasConfigVolume).To(BeTrue())
		})
	})

	Context("When Reconciling with NodePool.AdditionalVolumes", func() {
		buildSpec := func() opensearchv1.OpenSearchCluster {
			return opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Roles:     []string{"master"},
						},
						{
							Component: "data",
							Roles:     []string{"data"},
							AdditionalVolumes: []opensearchv1.AdditionalVolume{
								{
									Name: "snapshot-creds",
									Path: "/usr/share/opensearch/config/snapshot",
									ConfigMap: &corev1.ConfigMapVolumeSource{
										LocalObjectReference: corev1.LocalObjectReference{Name: "snapshot-creds"},
									},
									RestartPods: true,
								},
							},
						},
					},
				},
			}
		}

		reconcileWithConfigMapData := func(data map[string]string) ReconcilerContext {
			mockClient := k8s.NewMockK8sClient(GinkgoT())
			mockClient.EXPECT().Context().Return(context.Background())
			mockClient.EXPECT().GetConfigMap("snapshot-creds", clusterName).
				Return(corev1.ConfigMap{Data: data}, nil)

			spec := buildSpec()
			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)
			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())
			return reconcilerContext
		}

		It("should attach the volumes only to the nodepool that declares them", func() {
			reconcilerContext := reconcileWithConfigMapData(map[string]string{"key": "v1"})

			Expect(reconcilerContext.Volumes).To(BeEmpty())
			Expect(reconcilerContext.VolumeMounts).To(BeEmpty())

			found, masters := reconcilerContext.fetchNodePoolHash("masters")
			Expect(found).To(BeTrue())
			Expect(masters.Volumes).To(BeEmpty())
			Expect(masters.VolumeMounts).To(BeEmpty())

			found, data := reconcilerContext.fetchNodePoolHash("data")
			Expect(found).To(BeTrue())
			Expect(data.Volumes).To(HaveLen(1))
			Expect(data.Volumes[0].Name).To(Equal("snapshot-creds"))
			Expect(data.VolumeMounts).To(HaveLen(1))
			Expect(data.VolumeMounts[0].MountPath).To(Equal("/usr/share/opensearch/config/snapshot"))
		})

		It("should only change the hash of the nodepool whose volume content changed", func() {
			before := reconcileWithConfigMapData(map[string]string{"key": "v1"})
			after := reconcileWithConfigMapData(map[string]string{"key": "v2"})

			_, mastersBefore := before.fetchNodePoolHash("masters")
			_, mastersAfter := after.fetchNodePoolHash("masters")
			Expect(mastersAfter.ConfigHash).To(Equal(mastersBefore.ConfigHash))

			_, dataBefore := before.fetchNodePoolHash("data")
			_, dataAfter := after.fetchNodePoolHash("data")
			Expect(dataBefore.ConfigHash).ToNot(BeEmpty())
			Expect(dataAfter.ConfigHash).ToNot(Equal(dataBefore.ConfigHash))
		})
	})

	Context("When Reconciling with values containing special YAML characters", func() {
		It("should properly quote values with asterisks", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"reindex.remote.allowlist": "*.svc.cluster.local:9200",
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			// The value should be quoted to avoid YAML parsing errors
			// YAML library may use single or double quotes, but it should be quoted
			Expect(strings.Contains(data, `reindex.remote.allowlist:`)).To(BeTrue())
			Expect(strings.Contains(data, `*.svc.cluster.local:9200`)).To(BeTrue())
			// Check that the value is quoted (either single or double quotes)
			// The YAML library should quote strings starting with *
			quotedPattern := `"*.svc.cluster.local:9200"`       // double quotes
			singleQuotedPattern := `'*.svc.cluster.local:9200'` // single quotes
			Expect(strings.Contains(data, quotedPattern) || strings.Contains(data, singleQuotedPattern)).To(BeTrue(),
				"Expected value to be quoted, but got: %s", data)
		})

		It("should properly handle JSON array values", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"plugins.security.restapi.roles_enabled": `["all_access", "security_rest_api_access"]`,
							"reindex.remote.allowlist":               `["*.svc.cluster.local:9200", "other.host:9200"]`,
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			// JSON array values should be parsed and marshaled as YAML arrays
			Expect(strings.Contains(data, `plugins.security.restapi.roles_enabled:`)).To(BeTrue())
			Expect(strings.Contains(data, `reindex.remote.allowlist:`)).To(BeTrue())
			// Arrays should contain the values
			Expect(strings.Contains(data, "all_access")).To(BeTrue())
			Expect(strings.Contains(data, "security_rest_api_access")).To(BeTrue())
			Expect(strings.Contains(data, "*.svc.cluster.local:9200")).To(BeTrue())
			Expect(strings.Contains(data, "other.host:9200")).To(BeTrue())
		})

		It("should properly handle JSON object values", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"test.object": `{"key": "value", "number": 123}`,
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			// JSON object should be parsed and marshaled as YAML object
			Expect(strings.Contains(data, `test.object:`)).To(BeTrue())
			Expect(strings.Contains(data, "key:")).To(BeTrue())
			Expect(strings.Contains(data, "value")).To(BeTrue())
			Expect(strings.Contains(data, "number:")).To(BeTrue())
			Expect(strings.Contains(data, "123")).To(BeTrue())
		})

		It("should properly handle boolean and numeric values", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"test.boolean": "true",
							"test.number":  "123",
							"test.float":   "123.45",
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			// Boolean and numeric values should be unquoted
			Expect(strings.Contains(data, `test.boolean:`)).To(BeTrue())
			Expect(strings.Contains(data, `test.number:`)).To(BeTrue())
			Expect(strings.Contains(data, `test.float:`)).To(BeTrue())
			// Values should be present and unquoted (YAML library handles this)
			Expect(strings.Contains(data, "true")).To(BeTrue())
			Expect(strings.Contains(data, "123")).To(BeTrue())
			Expect(strings.Contains(data, "123.45")).To(BeTrue())
		})

		It("should properly handle strings that look like numbers but aren't", func() {
			mockClient := k8s.NewMockK8sClient(GinkgoT())

			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName,
					Namespace: clusterName,
					UID:       "dummyuid",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						AdditionalConfig: map[string]string{
							"test.string1": "123abc",
							"test.string2": "123.45.67",
						},
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "test",
							Roles: []string{
								"master",
								"data",
							},
						},
					},
				},
			}

			mockClient.EXPECT().Scheme().Return(scheme.Scheme)
			mockClient.EXPECT().Context().Return(context.Background())
			var createdConfigMap *corev1.ConfigMap
			mockClient.On("CreateConfigMap", mock.Anything).
				Return(func(cm *corev1.ConfigMap) (*ctrl.Result, error) {
					createdConfigMap = cm
					return &ctrl.Result{}, nil
				})

			reconcilerContext := NewReconcilerContext(&helpers.MockEventRecorder{}, &spec, spec.Spec.NodePools)

			underTest := newConfigurationReconciler(
				mockClient,
				&helpers.MockEventRecorder{},
				&reconcilerContext,
				&spec,
			)
			_, err := underTest.Reconcile()
			Expect(err).ToNot(HaveOccurred())

			Expect(createdConfigMap).ToNot(BeNil())
			data, exists := createdConfigMap.Data["opensearch.yml"]
			Expect(exists).To(BeTrue())
			// Strings that aren't valid numbers should be quoted
			Expect(strings.Contains(data, `test.string1:`)).To(BeTrue())
			Expect(strings.Contains(data, `test.string2:`)).To(BeTrue())
			Expect(strings.Contains(data, "123abc")).To(BeTrue())
			Expect(strings.Contains(data, "123.45.67")).To(BeTrue())
		})
	})
})
