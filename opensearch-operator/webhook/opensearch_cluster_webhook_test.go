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

package webhook

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var _ = Describe("OpenSearchClusterValidator", func() {
	var (
		validator  *OpenSearchClusterValidator
		ctx        context.Context
		scheme     *runtime.Scheme
		fakeClient client.Client
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		_ = opensearchv1.AddToScheme(scheme)
		_ = corev1.AddToScheme(scheme)
		fakeClient = fake.NewClientBuilder().WithScheme(scheme).Build()
		validator = &OpenSearchClusterValidator{
			Client: fakeClient,
		}
		validator.decoder = admission.NewDecoder(scheme)
	})

	Describe("ValidateCreate", func() {
		It("should allow valid cluster creation", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should reject cluster with duplicate node pool component names", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"master"},
						},
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"data"},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("duplicate node pool component name 'masters'"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject transport TLS enabled without generate or secret", func() {
			enabled := true
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Enabled:  &enabled,
								Generate: false,
								TlsCertificateConfig: opensearchv1.TlsCertificateConfig{
									Secret: corev1.LocalObjectReference{Name: ""}, // Empty secret name
								},
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("transport TLS is enabled but neither generate nor secret is provided"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject transport TLS with generate false and no secret when enabled is unset", func() {
			// Enabled left nil: transport TLS defaults to enabled whenever the block is
			// present (see helpers.IsTransportTlsEnabled), so this must be rejected too.
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Generate: false,
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("transport TLS is enabled but neither generate nor secret is provided"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow transport TLS with generate true and enabled unset", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Generate: true,
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should reject HTTP TLS enabled without generate or secret", func() {
			enabled := true
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Http: &opensearchv1.TlsConfigHttp{
								Enabled:  &enabled,
								Generate: false,
								TlsCertificateConfig: opensearchv1.TlsCertificateConfig{
									Secret: corev1.LocalObjectReference{Name: ""}, // Empty secret name
								},
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("HTTP TLS is enabled but neither generate nor secret is provided"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject HTTP TLS with generate false and no secret when enabled is unset", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Http: &opensearchv1.TlsConfigHttp{
								Generate: false,
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("HTTP TLS is enabled but neither generate nor secret is provided"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow transport TLS with generate enabled", func() {
			enabled := true
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Enabled:  &enabled,
								Generate: true,
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow transport TLS with secret provided", func() {
			enabled := true
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Enabled:  &enabled,
								Generate: false,
								TlsCertificateConfig: opensearchv1.TlsCertificateConfig{
									Secret: corev1.LocalObjectReference{Name: "my-tls-secret"},
								},
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow transport TLS with HTTP TLS explicitly disabled and no admin secret", func() {
			transportEnabled := true
			httpEnabled := false
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Enabled:  &transportEnabled,
								Generate: true,
							},
							Http: &opensearchv1.TlsConfigHttp{
								Enabled: &httpEnabled,
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should require an admin secret source when securityadmin can run", func() {
			enabled := true
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"cluster_manager"},
						},
					},
					Security: &opensearchv1.Security{
						Tls: &opensearchv1.TlsConfig{
							Transport: &opensearchv1.TlsConfigTransport{
								Enabled:  &enabled,
								Generate: true,
							},
							Http: &opensearchv1.TlsConfigHttp{
								Enabled: &enabled,
								TlsCertificateConfig: opensearchv1.TlsCertificateConfig{
									Secret: corev1.LocalObjectReference{Name: "my-http-tls-secret"},
								},
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("admin secret name is not provided but http.tls generate is not true"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject a node pool with an unknown role", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "nodes",
							Replicas:  3,
							Roles:     []string{"cluster_manger", "data"}, // typo
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("node pool 'nodes' has unknown role 'cluster_manger'"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject a cluster with no cluster-manager-eligible node pool with replicas >= 1", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.19.4",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "managers",
							Replicas:  0,
							Roles:     []string{"cluster_manager"},
						},
						{
							Component: "data",
							Replicas:  3,
							Roles:     []string{"data"},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("at least one node pool must have the cluster_manager role and replicas >= 1"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow a cluster manager pool named 'master' on 1.x versions", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "1.3.18",
					},
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"master"},
						},
					},
				},
			}

			warnings, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		Describe("search and warm roles", func() {
			It("should reject the search role combined with another role on 3.x", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "searchers", Replicas: 2, Roles: []string{"data", "search"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("node pool 'searchers': the 'search' role cannot be combined with other roles on OpenSearch 3.x"))
				Expect(warnings).To(BeEmpty())
			})

			It("should warn about a search-only pool on 3.x", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "searchers", Replicas: 2, Roles: []string{"search"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(ConsistOf(ContainSubstring("node pool 'searchers': on OpenSearch 3.x the 'search' role hosts search replicas")))
			})

			It("should leave search pools alone on 2.x", func() {
				cluster := clusterWithPools("2.19.4", opensearchv1.NodePool{Component: "searchers", Replicas: 2, Roles: []string{"data", "search"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should allow a dedicated warm pool without a cache size on 3.x", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "warm", Replicas: 2, Roles: []string{"warm"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should treat a pool with only warm roles as dedicated even if warm is repeated", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "warm", Replicas: 2, Roles: []string{"warm", "warm"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should reject a non-dedicated warm pool without a cache size on 3.x", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "hybrid", Replicas: 2, Roles: []string{"data", "warm"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("node pool 'hybrid': a 'warm' node pool with other roles must set node.search.cache.size"))
				Expect(warnings).To(BeEmpty())
			})

			It("should allow a non-dedicated warm pool with the cache size in its additionalConfig", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{
					Component:        "hybrid",
					Replicas:         2,
					Roles:            []string{"data", "warm"},
					AdditionalConfig: map[string]string{"node.search.cache.size": "50gb"},
				})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should allow a non-dedicated warm pool with the cache size in general.additionalConfig", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "hybrid", Replicas: 2, Roles: []string{"data", "warm"}})
				cluster.Spec.General.AdditionalConfig = map[string]string{"node.search.cache.size": "60%"}

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should leave a non-dedicated warm pool alone on 2.x", func() {
				cluster := clusterWithPools("2.19.4", opensearchv1.NodePool{Component: "hybrid", Replicas: 2, Roles: []string{"data", "warm"}})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should reject an invalid cache size on 3.x", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{
					Component:        "warm",
					Replicas:         2,
					Roles:            []string{"warm"},
					AdditionalConfig: map[string]string{"node.search.cache.size": "100%"},
				})

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("node pool 'warm': node.search.cache.size '100%' must be a percentage above 0% and below 100%"))
				Expect(warnings).To(BeEmpty())
			})

			It("should not check the cache size of pools without the warm role", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "data", Replicas: 2, Roles: []string{"data"}})
				cluster.Spec.General.AdditionalConfig = map[string]string{"node.search.cache.size": "0"}

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})

			It("should let the pool's cache size override general.additionalConfig", func() {
				cluster := clusterWithPools("3.0.0", opensearchv1.NodePool{
					Component:        "hybrid",
					Replicas:         2,
					Roles:            []string{"data", "warm"},
					AdditionalConfig: map[string]string{"node.search.cache.size": "0"},
				})
				cluster.Spec.General.AdditionalConfig = map[string]string{"node.search.cache.size": "50gb"}

				warnings, err := validator.ValidateCreate(ctx, cluster)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("node pool 'hybrid': node.search.cache.size '0'"))
				Expect(warnings).To(BeEmpty())
			})
		})
	})

	Describe("ValidateUpdate", func() {
		It("should allow deletion", func() {
			now := metav1.Now()
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
			}
			newCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-cluster",
					DeletionTimestamp: &now,
				},
			}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should reject storage class changes", func() {
			oldStorageClass := "old-storage-class"
			newStorageClass := "new-storage-class"
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Persistence: &opensearchv1.PersistenceConfig{
								PersistenceSource: opensearchv1.PersistenceSource{
									PVC: &opensearchv1.PVCSource{
										StorageClassName: &oldStorageClass,
									},
								},
							},
						},
					},
				},
			}
			newCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"master"},
							Persistence: &opensearchv1.PersistenceConfig{
								PersistenceSource: opensearchv1.PersistenceSource{
									PVC: &opensearchv1.PVCSource{
										StorageClassName: &newStorageClass,
									},
								},
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("storage class cannot be changed"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow storage class to remain the same", func() {
			storageClass := "my-storage-class"
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Persistence: &opensearchv1.PersistenceConfig{
								PersistenceSource: opensearchv1.PersistenceSource{
									PVC: &opensearchv1.PVCSource{
										StorageClassName: &storageClass,
									},
								},
							},
						},
					},
				},
			}
			newCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"master"},
							Persistence: &opensearchv1.PersistenceConfig{
								PersistenceSource: opensearchv1.PersistenceSource{
									PVC: &opensearchv1.PVCSource{
										StorageClassName: &storageClass,
									},
								},
							},
						},
					},
				},
			}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow adding new node pools", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
						},
					},
				},
			}
			newCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{
							Component: "masters",
							Replicas:  3,
							Roles:     []string{"master"},
						},
						{
							Component: "data",
						},
					},
				},
			}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should reject update with duplicate node pool component names", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{Component: "masters"},
						{Component: "data"},
					},
				},
			}
			newCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Spec: opensearchv1.ClusterSpec{
					NodePools: []opensearchv1.NodePool{
						{Component: "masters"},
						{Component: "masters"},
					},
				},
			}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("duplicate node pool component name 'masters'"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject version change when a custom image remains pinned", func() {
			image := "example.com/opensearch:custom-1"
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.11.0",
						ImageSpec: &opensearchv1.ImageSpec{
							Image: &image,
						},
					},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "2.12.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot change spec.general.version"))
			Expect(err.Error()).To(ContainSubstring("custom image is pinned"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow version change when the pinned custom image also changes", func() {
			oldImage := "example.com/opensearch:custom-1"
			newImage := "example.com/opensearch:custom-2"
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.11.0",
						ImageSpec: &opensearchv1.ImageSpec{
							Image: &oldImage,
						},
					},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "2.12.0"
			newCluster.Spec.General.Image = &newImage

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow version change when no custom image is pinned", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version: "2.11.0",
					},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "2.12.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should reject a version downgrade once the cluster has initialized", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "3.0.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "3.0.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "1.3.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid spec.general.version change"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject a version jump of more than one major version", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "3.0.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "3.0.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "5.0.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid spec.general.version change"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject an unparsable version", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "3.0.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "3.0.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "not-a-version"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid spec.general.version change"))
			Expect(warnings).To(BeEmpty())
		})

		It("should reject an invalid version transition even when a custom image changes at the same time", func() {
			oldImage := "example.com/opensearch:custom-1"
			newImage := "example.com/opensearch:custom-2"
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						Version:   "3.0.0",
						ImageSpec: &opensearchv1.ImageSpec{Image: &oldImage},
					},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "3.0.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "1.0.0"
			newCluster.Spec.General.Image = &newImage

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid spec.general.version change"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow a valid single major version jump once the cluster has initialized", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "2.11.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "2.11.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.0.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow an upgrade to a prerelease of the next major version", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "2.11.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "2.11.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.0.0-alpha1"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should not block unrelated changes when the spec already holds an invalid version", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "5.0.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "3.0.0"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.NodePools[0].Replicas = 5

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should not block a version change when the running version is not valid semver", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "latest"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
				Status: opensearchv1.ClusterStatus{Initialized: true, Version: "latest"},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.0.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should not validate version transitions before the cluster has initialized", func() {
			oldCluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster"},
				Spec: opensearchv1.ClusterSpec{
					General:   opensearchv1.GeneralConfig{Version: "3.0.0"},
					NodePools: []opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}},
				},
			}
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "1.0.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should reject an upgrade to 3.x that keeps a search pool", func() {
			oldCluster := clusterWithPools("2.19.4", opensearchv1.NodePool{Component: "snapshots", Replicas: 2, Roles: []string{"search"}})
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.0.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot change spec.general.version from 2.19.4 to 3.0.0 while node pool 'snapshots' has the 'search' role"))
			Expect(warnings).To(BeEmpty())
		})

		It("should allow other updates to a 2.x cluster with a search pool", func() {
			oldCluster := clusterWithPools("2.19.4", opensearchv1.NodePool{Component: "snapshots", Replicas: 2, Roles: []string{"data", "search"}})
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.NodePools[1].Replicas = 3

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow an upgrade to 3.x that changes the search pool to warm", func() {
			oldCluster := clusterWithPools("2.19.4", opensearchv1.NodePool{Component: "snapshots", Replicas: 2, Roles: []string{"search"}})
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.0.0"
			newCluster.Spec.NodePools[1].Roles = []string{"warm"}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should allow an upgrade to 3.x that changes data+search to data+warm with a cache size", func() {
			oldCluster := clusterWithPools("2.19.4", opensearchv1.NodePool{Component: "hybrid", Replicas: 2, Roles: []string{"data", "search"}})
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.0.0"
			newCluster.Spec.NodePools[1].Roles = []string{"data", "warm"}
			newCluster.Spec.NodePools[1].AdditionalConfig = map[string]string{"node.search.cache.size": "50gb"}

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("should only warn about a search pool once the cluster is on 3.x", func() {
			oldCluster := clusterWithPools("3.0.0", opensearchv1.NodePool{Component: "searchers", Replicas: 2, Roles: []string{"search"}})
			newCluster := oldCluster.DeepCopy()
			newCluster.Spec.General.Version = "3.1.0"

			warnings, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(ConsistOf(ContainSubstring("node pool 'searchers': on OpenSearch 3.x the 'search' role hosts search replicas")))
		})
	})

	Describe("spec.stopped", func() {
		var (
			emptyDir = &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
			hostPath = &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/opensearch"}}}
			// stopped is a cluster whose stop has taken effect with masters=3 and data=2.
			stopped = func() *opensearchv1.OpenSearchCluster {
				cluster := clusterWithPools("2.11.0", opensearchv1.NodePool{Component: "data", Replicas: 2, Roles: []string{"data"}})
				cluster.Spec.Stopped = true
				cluster.Status.Version = "2.11.0"
				cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: helpers.StopComponent, Status: helpers.StopStatusStopped, Conditions: []string{"masters=3", "persistence:masters=pvc", "data=2", "persistence:data=pvc"}}}
				return cluster
			}
		)

		It("should reject stopping a cluster with an emptyDir node pool", func() {
			cluster := stopped()
			cluster.Status = opensearchv1.ClusterStatus{}
			cluster.Spec.NodePools[1].Persistence = emptyDir
			_, err := validator.ValidateCreate(ctx, cluster)
			Expect(err).To(MatchError(ContainSubstring("node pool 'data' uses emptyDir")))

			running := cluster.DeepCopy()
			running.Spec.Stopped = false
			_, err = validator.ValidateCreate(ctx, running)
			Expect(err).NotTo(HaveOccurred())
			_, err = validator.ValidateUpdate(ctx, running, cluster)
			Expect(err).To(MatchError(ContainSubstring("node pool 'data' uses emptyDir")))
		})

		DescribeTable("should reject what a start would apply without a drain or an upgrade",
			func(stillStopped bool, mutate func(*opensearchv1.OpenSearchCluster), message string) {
				oldCluster := stopped()
				newCluster := oldCluster.DeepCopy()
				newCluster.Spec.Stopped = stillStopped
				mutate(newCluster)
				_, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
				Expect(err).To(MatchError(ContainSubstring(message)))
			},
			Entry("lowered replicas", true, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Replicas = 1 },
				"cannot lower the replicas of node pool 'data' below 2 while the cluster is stopped"),
			Entry("lowered replicas in the update that starts the cluster", false, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Replicas = 1 },
				"cannot lower the replicas of node pool 'data' below 2 while the cluster is stopped"),
			Entry("a new version", true, func(c *opensearchv1.OpenSearchCluster) { c.Spec.General.Version = "2.12.0" },
				"cannot change spec.general.version while the cluster is stopped"),
			Entry("a removed node pool", true, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools = c.Spec.NodePools[:1] },
				"cannot remove node pool 'data' while the cluster is stopped"),
			Entry("a renamed node pool", true, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Component = "hot" },
				"cannot remove node pool 'data' while the cluster is stopped"),
			Entry("a move to hostPath", true, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Persistence = hostPath },
				"cannot change the persistence of node pool 'data' while the cluster is stopped"),
			Entry("a move to emptyDir in the update that starts the cluster", false, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Persistence = emptyDir },
				"cannot change the persistence of node pool 'data' while the cluster is stopped"),
		)

		// The webhook was disabled when the node pool was removed.
		DescribeTable("should check a re-added node pool against its data volume at the stop",
			func(persistence *opensearchv1.PersistenceConfig, message string) {
				oldCluster := stopped()
				dataPool := oldCluster.Spec.NodePools[1]
				oldCluster.Spec.NodePools = oldCluster.Spec.NodePools[:1]
				newCluster := oldCluster.DeepCopy()
				dataPool.Persistence = persistence
				newCluster.Spec.NodePools = append(newCluster.Spec.NodePools, dataPool)
				_, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
				if message == "" {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(MatchError(ContainSubstring(message)))
				}
			},
			Entry("on another volume", hostPath, "cannot change the persistence of node pool 'data' while the cluster is stopped"),
			Entry("on the same volume", nil, ""),
		)

		DescribeTable("should allow changes a start can apply",
			func(oldMutate, newMutate func(*opensearchv1.OpenSearchCluster)) {
				oldCluster := stopped()
				oldMutate(oldCluster)
				newCluster := oldCluster.DeepCopy()
				newMutate(newCluster)
				_, err := validator.ValidateUpdate(ctx, oldCluster, newCluster)
				Expect(err).NotTo(HaveOccurred())
			},
			Entry("more replicas", func(*opensearchv1.OpenSearchCluster) {}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Replicas = 4 }),
			Entry("fewer replicas, but not below the count at the stop", func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Replicas = 4 },
				func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Replicas = 3 }),
			Entry("an added node pool", func(*opensearchv1.OpenSearchCluster) {}, func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools = append(c.Spec.NodePools, opensearchv1.NodePool{Component: "ingest", Replicas: 1, Roles: []string{"ingest"}})
			}),
			Entry("a new disk size, which is applied after the start", func(*opensearchv1.OpenSearchCluster) {}, func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools[1].DiskSize = resource.MustParse("50Gi")
			}),
			Entry("other node pool changes", func(*opensearchv1.OpenSearchCluster) {}, func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools[1].Labels = map[string]string{"tier": "hot"}
			}),
			Entry("other PVC settings", func(*opensearchv1.OpenSearchCluster) {}, func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools[1].Persistence = &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{PVC: &opensearchv1.PVCSource{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}}}
			}),
			Entry("the persistence of a node pool added while stopped", func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools = append(c.Spec.NodePools, opensearchv1.NodePool{Component: "ingest", Replicas: 1, Roles: []string{"ingest"}})
			}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[2].Persistence = hostPath }),
			Entry("setting the persistence back to what it was at the stop", func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools[1].Persistence = hostPath
			}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Persistence = nil }),
			Entry("other changes to a node pool whose persistence was changed while the webhook was disabled", func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.NodePools[1].Persistence = hostPath
			}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Labels = map[string]string{"tier": "hot"} }),
			// A spec changed while the webhook was disabled can be fixed one change at a time.
			Entry("setting back one of two changes made while the webhook was disabled", func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.General.Version = "2.12.0"
				c.Spec.NodePools[1].Replicas = 1
			}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.General.Version = "2.11.0" }),
			Entry("replicas changes while the stop is still waiting", func(c *opensearchv1.OpenSearchCluster) {
				c.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: helpers.StopComponent, Status: helpers.StopStatusWaiting, Description: "upgrading to 2.11.0"}}
			}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[1].Replicas = 1 }),
			Entry("a version change once the cluster has started", func(c *opensearchv1.OpenSearchCluster) {
				c.Spec.Stopped = false
				c.Status.ComponentsStatus = nil
			}, func(c *opensearchv1.OpenSearchCluster) { c.Spec.General.Version = "2.12.0" }),
		)
	})

	Describe("ValidateDelete", func() {
		It("should always allow deletion", func() {
			cluster := &opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
			}

			warnings, err := validator.ValidateDelete(ctx, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})
	})
})

// clusterWithPools returns a cluster on the given version with a cluster manager pool and the given pools.
func clusterWithPools(version string, pools ...opensearchv1.NodePool) *opensearchv1.OpenSearchCluster {
	return &opensearchv1.OpenSearchCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
		Spec: opensearchv1.ClusterSpec{
			General:   opensearchv1.GeneralConfig{Version: version},
			NodePools: append([]opensearchv1.NodePool{{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}}, pools...),
		},
	}
}
