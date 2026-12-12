package builders

import (
	"context"
	"fmt"
	"os"

	"k8s.io/utils/ptr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	monitoring "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func ClusterDescWithVersion(version string) opensearchv1.OpenSearchCluster {
	return opensearchv1.OpenSearchCluster{
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{
				Version: version,
			},
		},
	}
}

func ClusterDescWithKeystoreSecret(secretName string, keyMappings map[string]string) opensearchv1.OpenSearchCluster {
	return opensearchv1.OpenSearchCluster{
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{
				Keystore: []opensearchv1.KeystoreValue{
					{
						Secret: corev1.LocalObjectReference{
							Name: secretName,
						},
						KeyMappings: keyMappings,
					},
				},
			},
		},
	}
}

func ClusterDescWithBootstrapKeystoreSecret(secretName string, keyMappings map[string]string) opensearchv1.OpenSearchCluster {
	return opensearchv1.OpenSearchCluster{
		Spec: opensearchv1.ClusterSpec{
			Bootstrap: opensearchv1.BootstrapConfig{
				Keystore: []opensearchv1.KeystoreValue{
					{
						Secret: corev1.LocalObjectReference{
							Name: secretName,
						},
						KeyMappings: keyMappings,
					},
				},
			},
		},
	}
}

func ClusterDescWithAdditionalConfigs(addtitionalConfig map[string]string, bootstrapEnv []corev1.EnvVar) opensearchv1.OpenSearchCluster {
	return opensearchv1.OpenSearchCluster{
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{
				AdditionalConfig: addtitionalConfig,
			},
			Bootstrap: opensearchv1.BootstrapConfig{
				Env: bootstrapEnv,
			},
		},
	}
}

var _ = Describe("Builders", func() {
	When("Constructing a STS for a NodePool", func() {
		It("should accept every vendor value allowed by the CRD enum", func() {
			for _, vendor := range []string{"", "Opensearch", "Op", "OP", "os", "opensearch"} {
				clusterObject := ClusterDescWithVersion("2.2.1")
				clusterObject.Spec.General.Vendor = vendor
				Expect(func() {
					NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
				}).NotTo(Panic(), "vendor %q", vendor)
			}
		})
		It("should use Parallel podManagementPolicy", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(result.Spec.PodManagementPolicy).To(Equal(appsv1.ParallelPodManagement))
		})
		It("should include the init containers as SKIP_INIT_CONTAINER is not set", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(len(result.Spec.Template.Spec.InitContainers)).To(Equal(1))
		})
		It("should skip the init container as SKIP_INIT_CONTAINER is set", func() {
			_ = os.Setenv(helpers.SkipInitContainerEnvVariable, "true")
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(len(result.Spec.Template.Spec.InitContainers)).To(Equal(0))
			_ = os.Unsetenv(helpers.SkipInitContainerEnvVariable)
		})
		It("should include the init containers as SKIP_INIT_CONTAINER is not set", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(len(result.Spec.InitContainers)).To(Equal(1))
		})
		It("should skip the init container as SKIP_INIT_CONTAINER is set", func() {
			_ = os.Setenv(helpers.SkipInitContainerEnvVariable, "true")
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(len(result.Spec.InitContainers)).To(Equal(0))
			_ = os.Unsetenv(helpers.SkipInitContainerEnvVariable)
		})
		It("should only use valid roles", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager", "foobar", "ingest"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "cluster_manager,ingest",
			}))
		})
		It("should convert the master role", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"master"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "cluster_manager",
			}))
		})
		It("should convert the cluster_manager role", func() {
			clusterObject := ClusterDescWithVersion("1.3.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "master",
			}))
		})
		It("should accept the warm role without the searchable snapshot flag", func() {
			clusterObject := ClusterDescWithVersion("3.0.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"warm"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "warm",
			}))
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms512M -Xmx512M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})
		It("should convert the warm role", func() {
			clusterObject := ClusterDescWithVersion("2.0.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"warm"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "search",
			}))
		})
		It("should set node.roles to [] for coordinator-only nodes (OpenSearch 3.0+)", func() {
			clusterObject := ClusterDescWithVersion("3.0.0")
			nodePool := opensearchv1.NodePool{
				Component: "coordinators",
				Roles:     []string{},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "[]",
			}))
		})
		It("should have annotations added to node", func() {
			clusterObject := ClusterDescWithVersion("1.3.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager"},
				Annotations: map[string]string{
					"testAnnotationKey": "testAnnotationValue",
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Annotations).To(Equal(map[string]string{
				ConfigurationChecksumAnnotation: "foobar",
				"testAnnotationKey":             "testAnnotationValue",
			}))
		})
		It("should have annotations added to sts", func() {
			clusterObject := ClusterDescWithVersion("1.3.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager"},
				Annotations: map[string]string{
					"testAnnotationKey": "testAnnotationValue",
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Annotations).To(Equal(map[string]string{
				ConfigurationChecksumAnnotation: "foobar",
				"testAnnotationKey":             "testAnnotationValue",
			}))
		})
		It("should have a priority class name added to the node", func() {
			clusterObject := ClusterDescWithVersion("1.3.0")
			nodePool := opensearchv1.NodePool{
				Component:         "masters",
				Roles:             []string{"cluster_manager"},
				PriorityClassName: "default",
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.PriorityClassName).To(Equal("default"))
		})
		It("should use General.DefaultRepo for the InitHelper image if configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			customRepository := "mycustomrepo.cr"
			clusterObject.Spec.General.DefaultRepo = &customRepository
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.InitContainers[0].Image).To(Equal("mycustomrepo.cr/busybox:latest"))
		})
		It("should use InitHelper.Image as InitHelper image if configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			customImage := "mycustomrepo.cr/custombusybox:1.2.3"
			clusterObject.Spec.InitHelper = opensearchv1.InitHelperConfig{
				ImageSpec: &opensearchv1.ImageSpec{
					Image: &customImage,
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.InitContainers[0].Image).To(Equal("mycustomrepo.cr/custombusybox:1.2.3"))
		})
		It("should use defaults when no custom image is configured for InitHelper image", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.InitContainers[0].Image).To(Equal("docker.io/busybox:latest"))
		})
		It("should use node pool image when configured", func() {
			clusterObject := ClusterDescWithVersion("2.17.1")
			customImage := "custom/cuda-opensearch:2.17.1"
			nodePool := opensearchv1.NodePool{
				Component: "ml",
				Roles:     []string{"ml"},
				ImageSpec: &opensearchv1.ImageSpec{
					Image: &customImage,
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Image).To(Equal(customImage))
		})
		It("should use a custom dns name when env variable is set as cluster url", func() {
			customDns := "custom.domain"
			serviceName := "opensearch"
			namespace := "search"
			port := int32(9200)

			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.ServiceName = serviceName
			clusterObject.Namespace = namespace
			clusterObject.Spec.General.HttpPort = port

			_ = os.Setenv(helpers.DnsBaseEnvVariable, customDns)

			actualUrl := URLForCluster(&clusterObject)
			expectedUrl := fmt.Sprintf("http://%s.%s.svc.%s:%d", serviceName, namespace, customDns, port)

			Expect(actualUrl).To(Equal(expectedUrl))
		})

		It("should use operatorClusterURL when provided", func() {
			customHost := "opensearch.example.com"
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.OperatorClusterURL = &customHost

			actualUrl := URLForCluster(&clusterObject)
			// When HttpPort is 0 (default), ClusterURL should default to 9200
			expectedUrl := fmt.Sprintf("http://%s:9200", customHost)
			Expect(actualUrl).To(Equal(expectedUrl))
		})

		It("should properly setup the main command when installing plugins", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			pluginA := "some-plugin"
			pluginB := "another-plugin"

			clusterObject.Spec.General.PluginsList = []string{pluginA, pluginB}
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)

			installCmd := fmt.Sprintf(
				"./bin/opensearch-plugin install --batch '%s' '%s' && ./opensearch-docker-entrypoint.sh",
				pluginA,
				pluginB,
			)

			expected := []string{
				"/bin/bash",
				"-c",
				installCmd,
			}

			actual := result.Spec.Template.Spec.Containers[0].Command

			Expect(expected).To(Equal(actual))
		})

		It("should add experimental flag when the node.roles contains search and the version is below 2.7", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "search",
			}))

			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms512M -Xmx512M -Dopensearch.experimental.feature.searchable_snapshot.enabled=true -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})

		It("should not add experimental flag when the node.roles contains search and the version is 2.7 or above", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "node.roles",
				Value: "search",
			}))

			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms512M -Xmx512M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})

		It("should properly configure security contexts if set", func() {
			user := int64(1000)
			podSecurityContext := &corev1.PodSecurityContext{
				RunAsUser:    &user,
				RunAsGroup:   &user,
				RunAsNonRoot: ptr.To(true),
			}
			securityContext := &corev1.SecurityContext{
				Privileged:               ptr.To(false),
				AllowPrivilegeEscalation: ptr.To(false),
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.PodSecurityContext = podSecurityContext
			clusterObject.Spec.General.SecurityContext = securityContext
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.SecurityContext).To(Equal(podSecurityContext))
			Expect(result.Spec.Template.Spec.Containers[0].SecurityContext).To(Equal(securityContext))
		})

		It("should use the custom initHelper security context for init containers if set", func() {
			initSecurityContext := &corev1.SecurityContext{
				RunAsUser:      ptr.To(int64(0)),
				Privileged:     ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.SetVMMaxMapCount = ptr.To(true)
			clusterObject.Spec.InitHelper.SecurityContext = initSecurityContext
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			for _, container := range result.Spec.Template.Spec.InitContainers {
				Expect(container.SecurityContext).To(Equal(initSecurityContext))
			}

			bootstrapPod := NewBootstrapPod(&clusterObject, nil, nil)
			for _, container := range bootstrapPod.Spec.InitContainers {
				Expect(container.SecurityContext).To(Equal(initSecurityContext))
			}
		})

		It("should keep the default init container security contexts if no custom one is set", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.SetVMMaxMapCount = ptr.To(true)
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			initContainers := result.Spec.Template.Spec.InitContainers
			Expect(initContainers[0].Name).To(Equal("init"))
			Expect(initContainers[0].SecurityContext.RunAsUser).To(Equal(ptr.To(int64(0))))
			Expect(initContainers[1].Name).To(Equal("init-sysctl"))
			Expect(initContainers[1].SecurityContext.Privileged).To(Equal(ptr.To(true)))
		})
		It("should use default storageclass if no persistence specified", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
				// No persistence specified
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			var expected *string = nil
			actual := result.Spec.VolumeClaimTemplates[0].Spec.StorageClassName
			Expect(expected).To(Equal(actual))
		})
		It("should use default storageClass when persistence is specified without storageClass", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
				Persistence: &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{
					PVC: &opensearchv1.PVCSource{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					},
				}},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			var expected *string = nil
			actual := result.Spec.VolumeClaimTemplates[0].Spec.StorageClassName
			Expect(expected).To(Equal(actual))
		})
		It("should create empty storageClassName when explicitly set to empty", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			emptyString := ""
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
				Persistence: &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{
					PVC: &opensearchv1.PVCSource{
						StorageClassName: &emptyString,
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					},
				}},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			expected := &emptyString
			actual := result.Spec.VolumeClaimTemplates[0].Spec.StorageClassName
			Expect(expected).To(Equal(actual))
		})
		It("should use specific storageClassName when provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			specificClass := "fast-ssd"
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
				Persistence: &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{
					PVC: &opensearchv1.PVCSource{
						StorageClassName: &specificClass,
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					},
				}},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			expected := &specificClass
			actual := result.Spec.VolumeClaimTemplates[0].Spec.StorageClassName
			Expect(expected).To(Equal(actual))
		})
		It("should set jvm to half of memory request when memory request is set and jvm are not provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms1024M -Xmx1024M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})
		It("should set jvm to half of memory request when memory request is fraction and jvm are not provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("1.5Gi"),
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms768M -Xmx768M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})

		It("should set jvm to half of memory request when memory request is set in G and jvm are not provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("2G"),
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms953M -Xmx953M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})
		It("should set jvm to default when memory request and jvm are not provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms512M -Xmx512M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})
		It("should set NodePool.Jvm as jvm when it jvm is provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Jvm: "-Xms1024M -Xmx1024M",
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms1024M -Xmx1024M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})
		It("should set NodePool.jvm as jvm when jvm and memory request are provided", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Jvm: "-Xms1024M -Xmx1024M",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  "OPENSEARCH_JAVA_OPTS",
				Value: "-Xms1024M -Xmx1024M -Dopensearch.transport.cname_in_publish_address=true",
			}))
		})

		It("should include sidecar containers when specified", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
				SidecarContainers: []corev1.Container{
					{
						Name:  "log-shipper",
						Image: "fluent/fluent-bit:latest",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("64Mi"),
								corev1.ResourceCPU:    resource.MustParse("100m"),
							},
						},
					},
					{
						Name:  "metrics-collector",
						Image: "prom/node-exporter:latest",
						Ports: []corev1.ContainerPort{
							{
								Name:          "metrics",
								ContainerPort: 9100,
								Protocol:      "TCP",
							},
						},
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			// Should have 3 containers total: 1 main OpenSearch + 2 additional
			Expect(len(result.Spec.Template.Spec.Containers)).To(Equal(3))

			// First container should be the main OpenSearch container
			Expect(result.Spec.Template.Spec.Containers[0].Name).To(Equal("opensearch"))

			// Second container should be the first additional container
			Expect(result.Spec.Template.Spec.Containers[1].Name).To(Equal("log-shipper"))
			Expect(result.Spec.Template.Spec.Containers[1].Image).To(Equal("fluent/fluent-bit:latest"))
			Expect(result.Spec.Template.Spec.Containers[1].Resources.Requests[corev1.ResourceMemory]).To(Equal(resource.MustParse("64Mi")))
			Expect(result.Spec.Template.Spec.Containers[1].Resources.Requests[corev1.ResourceCPU]).To(Equal(resource.MustParse("100m")))

			// Third container should be the second additional container
			Expect(result.Spec.Template.Spec.Containers[2].Name).To(Equal("metrics-collector"))
			Expect(result.Spec.Template.Spec.Containers[2].Image).To(Equal("prom/node-exporter:latest"))
			Expect(len(result.Spec.Template.Spec.Containers[2].Ports)).To(Equal(1))
			Expect(result.Spec.Template.Spec.Containers[2].Ports[0].Name).To(Equal("metrics"))
			Expect(result.Spec.Template.Spec.Containers[2].Ports[0].ContainerPort).To(Equal(int32(9100)))
		})
		It("should include custom init containers that run before main container", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			initContainer := corev1.Container{
				Name:  "custom-init",
				Image: "custom-init:latest",
			}
			nodePool := opensearchv1.NodePool{
				InitContainers: []corev1.Container{initContainer},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.InitContainers).To(ContainElement(corev1.Container{
				Name:  "custom-init",
				Image: "custom-init:latest",
			}))
			for _, container := range result.Spec.Template.Spec.Containers {
				Expect(container.Name).NotTo(Equal("custom-init"))
			}
		})

		It("should include multiple custom init containers when specified", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			initContainer1 := corev1.Container{
				Name:  "custom-init1",
				Image: "custom-init1:latest",
			}
			initContainer2 := corev1.Container{
				Name:  "custom-init2",
				Image: "custom-init2:latest",
			}
			result := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{
				Roles:          []string{"cluster_manager"},
				InitContainers: []corev1.Container{initContainer1, initContainer2},
			}, "foobar", nil, nil)
			Expect(len(result.Spec.Template.Spec.InitContainers)).To(Equal(3))
			Expect(result.Spec.Template.Spec.InitContainers[0].Name).To(Equal("custom-init1"))
			Expect(result.Spec.Template.Spec.InitContainers[1].Name).To(Equal("custom-init2"))
		})

		It("should disable the security plugin through the entrypoint when no TLS is set", func() {
			disabledEnv := []corev1.EnvVar{
				{Name: "DISABLE_INSTALL_DEMO_CONFIG", Value: "true"},
				{Name: "DISABLE_SECURITY_PLUGIN", Value: "true"},
			}
			nodePool := opensearchv1.NodePool{Component: "masters", Roles: []string{"cluster_manager"}}
			clusterObject := ClusterDescWithVersion("2.2.1")

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.Containers[0].Env).To(ContainElements(disabledEnv))

			clusterObject.Spec.Security = &opensearchv1.Security{
				Tls: &opensearchv1.TlsConfig{Transport: &opensearchv1.TlsConfigTransport{Generate: true}},
			}
			sts = NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.Containers[0].Env).ToNot(ContainElement(disabledEnv[0]))
			Expect(sts.Spec.Template.Spec.Containers[0].Env).ToNot(ContainElement(disabledEnv[1]))
		})

		It("should let node pool env override the security plugin disable variables", func() {
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager"},
				Env: []corev1.EnvVar{
					{Name: "DISABLE_SECURITY_PLUGIN", Value: "false"},
				},
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			env := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil).Spec.Template.Spec.Containers[0].Env

			operatorIdx, userIdx := -1, -1
			for i, e := range env {
				if e.Name == "DISABLE_SECURITY_PLUGIN" && e.Value == "true" {
					operatorIdx = i
				}
				if e.Name == "DISABLE_SECURITY_PLUGIN" && e.Value == "false" {
					userIdx = i
				}
			}
			Expect(operatorIdx).To(BeNumerically(">=", 0))
			Expect(userIdx).To(BeNumerically(">", operatorIdx))
		})
	})

	When("Constructing a bootstrap pod", func() {
		It("should never become ready so that it stays out of the cluster service endpoints", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPod(&clusterObject, nil, nil)

			readinessProbe := result.Spec.Containers[0].ReadinessProbe
			Expect(readinessProbe).ToNot(BeNil())
			Expect(readinessProbe.Exec).ToNot(BeNil())
			Expect(readinessProbe.Exec.Command).To(Equal([]string{"/bin/false"}))
		})

		It("should be selected by the client services and resolvable through the discovery service", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(result.Labels).To(HaveKeyWithValue(helpers.ClusterLabel, clusterObject.Name))
			Expect(NewServiceForCR(&clusterObject).Spec.Selector).To(HaveKeyWithValue(helpers.ClusterLabel, clusterObject.Name))
			Expect(NewNodePortService(&clusterObject).Spec.Selector).To(HaveKeyWithValue(helpers.ClusterLabel, clusterObject.Name))
			Expect(NewDiscoveryServiceForCR(&clusterObject).Spec.PublishNotReadyAddresses).To(BeTrue())
		})

		It("should use General.DefaultRepo for the InitHelper image if configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			customRepository := "mycustomrepo.cr"
			clusterObject.Spec.General.DefaultRepo = &customRepository
			result := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(result.Spec.InitContainers[0].Image).To(Equal("mycustomrepo.cr/busybox:latest"))
		})

		It("should apply the ENV to the env variables", func() {
			mockKey := "server.basePath"

			mockEnv := []corev1.EnvVar{
				{
					Name:  mockKey,
					Value: "/opensearch-operated",
				},
			}
			clusterObject := ClusterDescWithAdditionalConfigs(nil, mockEnv)
			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(result.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  mockKey,
				Value: "/opensearch-operated",
			}))
		})

		It("should disable the security plugin through the entrypoint when no TLS is set", func() {
			disabledEnv := []corev1.EnvVar{
				{Name: "DISABLE_INSTALL_DEMO_CONFIG", Value: "true"},
				{Name: "DISABLE_SECURITY_PLUGIN", Value: "true"},
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			Expect(NewBootstrapPod(&clusterObject, nil, nil).Spec.Containers[0].Env).To(ContainElements(disabledEnv))

			clusterObject.Spec.Security = &opensearchv1.Security{
				Tls: &opensearchv1.TlsConfig{Transport: &opensearchv1.TlsConfigTransport{Generate: true}},
			}
			env := NewBootstrapPod(&clusterObject, nil, nil).Spec.Containers[0].Env
			Expect(env).ToNot(ContainElement(disabledEnv[0]))
			Expect(env).ToNot(ContainElement(disabledEnv[1]))
		})

		It("should let bootstrap env override the security plugin disable variables", func() {
			clusterObject := ClusterDescWithAdditionalConfigs(nil, []corev1.EnvVar{
				{Name: "DISABLE_SECURITY_PLUGIN", Value: "false"},
			})
			env := NewBootstrapPod(&clusterObject, nil, nil).Spec.Containers[0].Env

			operatorIdx, userIdx := -1, -1
			for i, e := range env {
				if e.Name == "DISABLE_SECURITY_PLUGIN" && e.Value == "true" {
					operatorIdx = i
				}
				if e.Name == "DISABLE_SECURITY_PLUGIN" && e.Value == "false" {
					userIdx = i
				}
			}
			Expect(operatorIdx).To(BeNumerically(">=", 0))
			Expect(userIdx).To(BeNumerically(">", operatorIdx))
		})

		It("should apply bootstrap pod annotations", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			expectedAnnotations := map[string]string{
				"custom-annotation":  "custom-value",
				"another-annotation": "another-value",
			}
			clusterObject.Spec.Bootstrap.Annotations = expectedAnnotations

			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(result.ObjectMeta.Annotations).To(Equal(expectedAnnotations))
		})

		It("should apply Bootstrap.Env when set", func() {
			mockKey1 := "server.basePath"
			mockKey2 := "server.rewriteBasePath"

			mockGeneralConfig := map[string]string{
				mockKey1: "/opensearch-operated",
			}
			mockBootstrapEnv := []corev1.EnvVar{
				{
					Name:  mockKey2,
					Value: "false",
				},
			}

			clusterObject := ClusterDescWithAdditionalConfigs(mockGeneralConfig, mockBootstrapEnv)
			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(result.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name:  mockKey2,
				Value: "false",
			}))
		})
		It("should properly setup the main command when installing plugins", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			pluginA := "some-plugin"
			pluginB := "another-plugin"

			clusterObject.Spec.Bootstrap.PluginsList = []string{pluginA, pluginB}
			result := NewBootstrapPod(&clusterObject, nil, nil)

			installCmd := fmt.Sprintf(
				"./bin/opensearch-plugin install --batch '%s' '%s' && ./opensearch-docker-entrypoint.sh",
				pluginA,
				pluginB,
			)

			expected := []string{
				"/bin/bash",
				"-c",
				installCmd,
			}

			actual := result.Spec.Containers[0].Command

			Expect(expected).To(Equal(actual))
		})

		It("should inherit General.PluginsList when Bootstrap.PluginsList is not set", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			pluginA := "repository-s3"
			pluginB := "analysis-icu"

			clusterObject.Spec.General.PluginsList = []string{pluginA, pluginB}
			// Bootstrap.PluginsList is not set
			result := NewBootstrapPod(&clusterObject, nil, nil)

			actual := result.Spec.Containers[0].Command
			Expect(len(actual)).To(Equal(3))
			Expect(actual[2]).To(ContainSubstring(pluginA))
			Expect(actual[2]).To(ContainSubstring(pluginB))
		})

		It("should override General.PluginsList with Bootstrap.PluginsList when explicitly set", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			generalPlugin := "repository-s3"
			bootstrapPluginA := "custom-plugin-a"
			bootstrapPluginB := "custom-plugin-b"

			clusterObject.Spec.General.PluginsList = []string{generalPlugin}
			clusterObject.Spec.Bootstrap.PluginsList = []string{bootstrapPluginA, bootstrapPluginB}
			result := NewBootstrapPod(&clusterObject, nil, nil)

			// Should use Bootstrap.PluginsList, not General.PluginsList
			actual := result.Spec.Containers[0].Command
			Expect(len(actual)).To(Equal(3))
			Expect(actual[2]).To(ContainSubstring(bootstrapPluginA))
			Expect(actual[2]).To(ContainSubstring(bootstrapPluginB))
			Expect(actual[2]).NotTo(ContainSubstring(generalPlugin))
		})

		It("should use no plugins when both General.PluginsList and Bootstrap.PluginsList are empty", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			// Neither list is set
			result := NewBootstrapPod(&clusterObject, nil, nil)

			actual := result.Spec.Containers[0].Command
			Expect(len(actual)).To(Equal(3))
			Expect(actual[2]).To(Equal("./opensearch-docker-entrypoint.sh"))
		})

		It("should use PVC for data volume instead of emptyDir", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPod(&clusterObject, nil, nil)

			// Find the data volume
			var dataVolume *corev1.Volume
			for i, volume := range result.Spec.Volumes {
				if volume.Name == "data" {
					dataVolume = &result.Spec.Volumes[i]
					break
				}
			}

			Expect(dataVolume).NotTo(BeNil())
			Expect(dataVolume.VolumeSource.PersistentVolumeClaim).NotTo(BeNil())
			Expect(dataVolume.VolumeSource.PersistentVolumeClaim.ClaimName).To(Equal(fmt.Sprintf("%s-bootstrap-data", clusterObject.Name)))
			Expect(dataVolume.VolumeSource.EmptyDir).To(BeNil())
		})
	})

	When("Constructing a bootstrap pod with Keystore Values", func() {
		It("should create a proper initContainer", func() {
			mockSecretName := "some-secret"
			clusterObject := ClusterDescWithBootstrapKeystoreSecret(mockSecretName, nil)

			result := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(result.Spec.InitContainers[1].VolumeMounts).To(ContainElements([]corev1.VolumeMount{
				{
					Name:      "keystore",
					MountPath: "/tmp/keystore",
				},
				{
					Name:      "keystore-" + mockSecretName,
					MountPath: "/tmp/keystoreSecrets/" + mockSecretName,
				},
			}))
		})

		It("should mount the prefilled keystore into the opensearch container", func() {
			mockSecretName := "some-secret"
			clusterObject := ClusterDescWithBootstrapKeystoreSecret(mockSecretName, nil)
			result := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(result.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      "keystore",
				MountPath: "/usr/share/opensearch/config/opensearch.keystore",
				SubPath:   "opensearch.keystore",
			}))
		})

		It("should properly rename secret keys when key mappings are given", func() {
			mockSecretName := "some-secret"
			oldKey := "old-key"
			newKey := "new-key"

			keyMappings := map[string]string{
				oldKey: newKey,
			}
			clusterObject := ClusterDescWithBootstrapKeystoreSecret(mockSecretName, keyMappings)
			result := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(result.Spec.InitContainers[1].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      "keystore-" + mockSecretName,
				MountPath: "/tmp/keystoreSecrets/" + mockSecretName + "/" + newKey,
				SubPath:   oldKey,
			}))
		})
		When("Constructing a bootstrap pod with Volumes", func() {
			It("should include all the required volumes and mounts", func() {
				clusterObject := opensearchv1.OpenSearchCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-cluster",
						Namespace: "test-namespace",
					},
					Spec: opensearchv1.ClusterSpec{
						General: opensearchv1.GeneralConfig{
							PluginsList: []string{"repository-s3"},
						},
					},
				}

				// Create the volumes that would come from the configuration reconciler
				volumes := []corev1.Volume{
					{
						Name: "rw-conf",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
					{
						Name: "rw-logs",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
					{
						Name: "rw-plugins",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
				}

				volumeMounts := []corev1.VolumeMount{
					{
						Name:      "rw-conf",
						MountPath: "/usr/share/opensearch/conf",
					},
					{
						Name:      "rw-logs",
						MountPath: "/usr/share/opensearch/logs",
					},
					{
						Name:      "rw-plugins",
						MountPath: "/usr/share/opensearch/plugins",
					},
				}

				result := NewBootstrapPod(&clusterObject, volumes, volumeMounts)

				Expect(len(result.Spec.Volumes)).To(Equal(4))
				Expect(result.Spec.Volumes[0].Name).To(Equal(volumes[0].Name))
				Expect(result.Spec.Volumes[1].Name).To(Equal(volumes[1].Name))
				Expect(result.Spec.Volumes[2].Name).To(Equal(volumes[2].Name))

				Expect(len(result.Spec.Containers)).To(Equal(1))
				Expect(len(result.Spec.Containers[0].VolumeMounts)).To(Equal(4))
				Expect(result.Spec.Containers[0].VolumeMounts[0].Name).To(Equal(volumeMounts[0].Name))
				Expect(result.Spec.Containers[0].VolumeMounts[1].Name).To(Equal(volumeMounts[1].Name))
				Expect(result.Spec.Containers[0].VolumeMounts[2].Name).To(Equal(volumeMounts[2].Name))
			})
		})
	})

	When("Constructing a bootstrap PVC", func() {
		It("should create a PVC with correct name and storage size", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPVC(&clusterObject)

			expectedName := fmt.Sprintf("%s-bootstrap-data", clusterObject.Name)
			Expect(result.Name).To(Equal(expectedName))
			Expect(result.Namespace).To(Equal(clusterObject.Namespace))
			Expect(result.Spec.AccessModes).To(ContainElement(corev1.ReadWriteOnce))
			Expect(result.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse("1Gi")))
		})

		It("should use custom storage size from bootstrap resources", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.Bootstrap.DiskSize = resource.MustParse("2Gi")
			result := NewBootstrapPVC(&clusterObject)

			Expect(result.Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(resource.MustParse("2Gi")))
		})

		It("should have correct labels for cluster identification", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPVC(&clusterObject)

			Expect(result.Labels).To(HaveKeyWithValue(helpers.ClusterLabel, clusterObject.Name))
		})

		It("should use custom storage class when specified", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			storageClass := "fast-ssd"
			clusterObject.Spec.Bootstrap.StorageClassName = &storageClass
			result := NewBootstrapPVC(&clusterObject)

			Expect(result.Spec.StorageClassName).ToNot(BeNil())
			Expect(*result.Spec.StorageClassName).To(Equal("fast-ssd"))
		})

		It("should not set storage class when not specified", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			result := NewBootstrapPVC(&clusterObject)

			Expect(result.Spec.StorageClassName).To(BeNil())
		})
	})

	When("Constructing a STS for a NodePool with Keystore Values", func() {
		It("should create a proper initContainer", func() {
			mockSecretName := "some-secret"
			clusterObject := ClusterDescWithKeystoreSecret(mockSecretName, nil)
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager", "foobar", "ingest"},
			}

			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.InitContainers[1].VolumeMounts).To(ContainElements([]corev1.VolumeMount{
				{
					Name:      "keystore",
					MountPath: "/tmp/keystore",
				},
				{
					Name:      "keystore-" + mockSecretName,
					MountPath: "/tmp/keystoreSecrets/" + mockSecretName,
				},
			}))
		})

		It("should mount the prefilled keystore into the opensearch container", func() {
			mockSecretName := "some-secret"
			clusterObject := ClusterDescWithKeystoreSecret(mockSecretName, nil)
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager", "foobar", "ingest"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      "keystore",
				MountPath: "/usr/share/opensearch/config/opensearch.keystore",
				SubPath:   "opensearch.keystore",
			}))
		})

		It("should properly rename secret keys when key mappings are given", func() {
			mockSecretName := "some-secret"
			oldKey := "old-key"
			newKey := "new-key"

			keyMappings := map[string]string{
				oldKey: newKey,
			}
			clusterObject := ClusterDescWithKeystoreSecret(mockSecretName, keyMappings)
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager", "foobar", "ingest"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.InitContainers[1].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      "keystore-" + mockSecretName,
				MountPath: "/tmp/keystoreSecrets/" + mockSecretName + "/" + newKey,
				SubPath:   oldKey,
			}))
		})
	})

	When("Creating a cluster without a confMgmt block", func() {
		It("should default smartScaler to true", func() {
			namespaceName := "confmgmt-default"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			// A typed client always serializes confMgmt (smartScaler has no omitempty),
			// so mimic a user manifest that omits the block entirely.
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "opensearch.org/v1",
				"kind":       "OpenSearchCluster",
				"metadata":   map[string]interface{}{"name": "no-confmgmt", "namespace": namespaceName},
				"spec": map[string]interface{}{
					"general":   map[string]interface{}{"version": "2.2.1", "serviceName": "no-confmgmt"},
					"nodePools": []interface{}{map[string]interface{}{"component": "masters", "replicas": int64(1), "roles": []interface{}{"cluster_manager", "data"}}},
				},
			}}
			Expect(k8sClient.Create(context.Background(), obj)).To(Succeed())

			cluster := opensearchv1.OpenSearchCluster{}
			Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: "no-confmgmt", Namespace: namespaceName}, &cluster)).To(Succeed())
			Expect(cluster.Spec.ConfMgmt.SmartScaler).To(BeTrue())
		})

		It("should keep smartScaler true after a typed Update (finalizer write path)", func() {
			namespaceName := "confmgmt-finalizer"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "opensearch.org/v1",
				"kind":       "OpenSearchCluster",
				"metadata":   map[string]interface{}{"name": "confmgmt-update", "namespace": namespaceName},
				"spec": map[string]interface{}{
					"general":   map[string]interface{}{"version": "2.2.1", "serviceName": "confmgmt-update"},
					"nodePools": []interface{}{map[string]interface{}{"component": "masters", "replicas": int64(1), "roles": []interface{}{"cluster_manager", "data"}}},
				},
			}}
			Expect(k8sClient.Create(context.Background(), obj)).To(Succeed())

			cluster := opensearchv1.OpenSearchCluster{}
			key := types.NamespacedName{Name: "confmgmt-update", Namespace: namespaceName}
			Expect(k8sClient.Get(context.Background(), key, &cluster)).To(Succeed())
			Expect(cluster.Spec.ConfMgmt.SmartScaler).To(BeTrue())

			// Mimic the cluster controller adding a finalizer and rewriting the object.
			cluster.Finalizers = append(cluster.Finalizers, "Opensearch")
			Expect(k8sClient.Update(context.Background(), &cluster)).To(Succeed())

			updated := opensearchv1.OpenSearchCluster{}
			Expect(k8sClient.Get(context.Background(), key, &updated)).To(Succeed())
			Expect(updated.Spec.ConfMgmt.SmartScaler).To(BeTrue())
		})

		It("should keep an explicit smartScaler false", func() {
			namespaceName := "confmgmt-explicit-false"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "opensearch.org/v1",
				"kind":       "OpenSearchCluster",
				"metadata":   map[string]interface{}{"name": "confmgmt-false", "namespace": namespaceName},
				"spec": map[string]interface{}{
					"general":   map[string]interface{}{"version": "2.2.1", "serviceName": "confmgmt-false"},
					"confMgmt":  map[string]interface{}{"smartScaler": false},
					"nodePools": []interface{}{map[string]interface{}{"component": "masters", "replicas": int64(1), "roles": []interface{}{"cluster_manager", "data"}}},
				},
			}}
			Expect(k8sClient.Create(context.Background(), obj)).To(Succeed())

			cluster := opensearchv1.OpenSearchCluster{}
			Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: "confmgmt-false", Namespace: namespaceName}, &cluster)).To(Succeed())
			Expect(cluster.Spec.ConfMgmt.SmartScaler).To(BeFalse())
		})

		It("should default smartScaler when confMgmt is an empty object", func() {
			namespaceName := "confmgmt-empty-object"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "opensearch.org/v1",
				"kind":       "OpenSearchCluster",
				"metadata":   map[string]interface{}{"name": "confmgmt-empty", "namespace": namespaceName},
				"spec": map[string]interface{}{
					"general":   map[string]interface{}{"version": "2.2.1", "serviceName": "confmgmt-empty"},
					"confMgmt":  map[string]interface{}{},
					"nodePools": []interface{}{map[string]interface{}{"component": "masters", "replicas": int64(1), "roles": []interface{}{"cluster_manager", "data"}}},
				},
			}}
			Expect(k8sClient.Create(context.Background(), obj)).To(Succeed())

			cluster := opensearchv1.OpenSearchCluster{}
			Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: "confmgmt-empty", Namespace: namespaceName}, &cluster)).To(Succeed())
			Expect(cluster.Spec.ConfMgmt.SmartScaler).To(BeTrue())
		})
	})

	When("Checking for AllMastersReady", func() {
		It("should map all roles based on version", func() {
			namespaceName := "rolemapping"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = namespaceName
			clusterObject.Name = "foobar"
			clusterObject.Spec.General.ServiceName = "foobar"
			clusterObject.Spec.General.HttpPort = 9200
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			sts.Status.ReadyReplicas = 2
			Expect(k8sClient.Create(context.Background(), sts)).To(Not(HaveOccurred()))
			result := AllMastersReady(context.Background(), k8sClient, &clusterObject)
			Expect(result).To(BeFalse())
		})

		It("should handle a mapped master role", func() {
			namespaceName := "rolemapping-v1v2"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = namespaceName
			clusterObject.Name = "foobar-v1v2"
			clusterObject.Spec.General.ServiceName = "foobar-v1v2"
			clusterObject.Spec.General.HttpPort = 9200
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"master", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			sts.Status.ReadyReplicas = 2
			Expect(k8sClient.Create(context.Background(), sts)).To(Not(HaveOccurred()))
			result := AllMastersReady(context.Background(), k8sClient, &clusterObject)
			Expect(result).To(BeFalse())
		})

		It("should handle a v1 master role", func() {
			namespaceName := "rolemapping-v1"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			clusterObject := ClusterDescWithVersion("1.3.0")
			clusterObject.Namespace = namespaceName
			clusterObject.Name = "foobar-v1"
			clusterObject.Spec.General.ServiceName = "foobar-v1"
			clusterObject.Spec.General.HttpPort = 9200
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"master", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			sts.Status.ReadyReplicas = 2
			Expect(k8sClient.Create(context.Background(), sts)).To(Not(HaveOccurred()))
			result := AllMastersReady(context.Background(), k8sClient, &clusterObject)
			Expect(result).To(BeFalse())
		})

		It("should return false when no cluster-manager node pool exists", func() {
			clusterObject := ClusterDescWithVersion("3.7.0")
			clusterObject.Namespace = "default"
			clusterObject.Name = "no-masters"
			clusterObject.Spec.NodePools = []opensearchv1.NodePool{{
				Replicas:  1,
				Component: "data",
				Roles:     []string{"data"},
			}}
			Expect(AllMastersReady(context.Background(), k8sClient, &clusterObject)).To(BeFalse())
		})

		It("should return false when the STS exists but no pods are ready", func() {
			namespaceName := "allmastersready-unready"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			clusterObject := ClusterDescWithVersion("3.7.0")
			clusterObject.Namespace = namespaceName
			clusterObject.Name = "unready"
			clusterObject.Spec.General.ServiceName = "unready"
			clusterObject.Spec.General.HttpPort = 9200
			nodePool := opensearchv1.NodePool{
				Replicas:  1,
				Component: "master",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("unready", &clusterObject, nodePool, "hash", nil, nil)
			Expect(k8sClient.Create(context.Background(), sts)).To(Not(HaveOccurred()))
			Expect(AllMastersReady(context.Background(), k8sClient, &clusterObject)).To(BeFalse())
		})

		It("should return true when all cluster-manager pods are ready", func() {
			namespaceName := "allmastersready-ready"
			Expect(CreateNamespace(k8sClient, namespaceName)).Should(Succeed())
			clusterObject := ClusterDescWithVersion("3.7.0")
			clusterObject.Namespace = namespaceName
			clusterObject.Name = "ready"
			clusterObject.Spec.General.ServiceName = "ready"
			clusterObject.Spec.General.HttpPort = 9200
			nodePool := opensearchv1.NodePool{
				Replicas:  1,
				Component: "master",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("ready", &clusterObject, nodePool, "hash", nil, nil)
			Expect(k8sClient.Create(context.Background(), sts)).To(Not(HaveOccurred()))

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-0", sts.Name),
					Namespace: namespaceName,
					Labels: map[string]string{
						helpers.ClusterLabel:  clusterObject.Name,
						helpers.NodePoolLabel: nodePool.Component,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "opensearch",
						Image: "opensearchproject/opensearch:3.7.0",
					}},
				},
			}
			Expect(k8sClient.Create(context.Background(), pod)).To(Not(HaveOccurred()))
			pod.Status.Conditions = []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}}
			Expect(k8sClient.Status().Update(context.Background(), pod)).To(Succeed())

			Expect(AllMastersReady(context.Background(), k8sClient, &clusterObject)).To(BeTrue())
		})
	})

	When("Listing expected master node names", func() {
		It("should return one pod name per replica of each cluster-manager pool", func() {
			clusterObject := ClusterDescWithVersion("3.7.0")
			clusterObject.Name = "names"
			clusterObject.Spec.NodePools = []opensearchv1.NodePool{
				{Replicas: 2, Component: "masters", Roles: []string{"cluster_manager"}},
				{Replicas: 3, Component: "data", Roles: []string{"data"}},
				{Replicas: 1, Component: "mixed", Roles: []string{"master", "data"}},
			}
			Expect(ExpectedMasterNodeNames(&clusterObject)).To(Equal([]string{
				"names-masters-0", "names-masters-1", "names-mixed-0",
			}))
		})
	})

	When("Using custom command for OpenSearch startup", func() {
		It("it should use the specified startup command", func() {
			namespaceName := "customcommand"
			customCommand := "/myentrypoint.sh"
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = namespaceName
			clusterObject.Name = "foobar"
			clusterObject.Spec.General.Command = customCommand
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.Containers[0].Command[2]).To(Equal(customCommand))
		})
	})

	When("Configuring a serviceAccount", func() {
		It("should set it for all cluster pods and the securityconfig-update job", func() {
			const serviceAccount = "my-test-serviceaccount"
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = "foobar"
			clusterObject.Name = "foobar"
			clusterObject.Spec.General.ServiceAccount = serviceAccount
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.ServiceAccountName).To(Equal(serviceAccount))

			job := NewSecurityconfigUpdateJob(&clusterObject, "foobar", "foobar", "foobar", "", "admin-cert", "", "cmd", nil, nil)
			Expect(job.Spec.Template.Spec.ServiceAccountName).To(Equal(serviceAccount))
		})
	})

	When("building services with annotations", func() {
		It("should populate the NewServiceForCR function with ", func() {
			clusterName := "opensearch"
			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: clusterName, UID: "dummyuid"},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						ServiceName: clusterName,
						Annotations: map[string]string{
							"testAnnotationKey":  "testValue",
							"testAnnotationKey2": "testValue2",
						},
					},
				},
			}
			result := NewServiceForCR(&spec)
			Expect(result.Annotations).To(Equal(map[string]string{
				"testAnnotationKey":  "testValue",
				"testAnnotationKey2": "testValue2",
			}))
		})

		It("should populate the NewHeadlessServiceForNodePool function with ", func() {
			clusterName := "opensearch"
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
				Annotations: map[string]string{
					"testAnnotationKey": "testValue",
				},
			}
			spec := opensearchv1.OpenSearchCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: clusterName, UID: "dummyuid"},
				Spec: opensearchv1.ClusterSpec{
					General: opensearchv1.GeneralConfig{
						ServiceName: clusterName,
						Annotations: map[string]string{
							"testAnnotationKey2": "testValue2",
						},
					},
				},
			}
			result := NewHeadlessServiceForNodePool(&spec, &nodePool)
			Expect(result.Annotations).To(Equal(map[string]string{
				"testAnnotationKey":  "testValue",
				"testAnnotationKey2": "testValue2",
			}))
		})
	})

	When("Using custom probe timeouts and thresholds for OpenSearch startup", func() {
		It("should have default probes timeouts and thresholds", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.InitialDelaySeconds).To(Equal(int32(10)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.TimeoutSeconds).To(Equal(int32(5)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.PeriodSeconds).To(Equal(int32(20)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.SuccessThreshold).To(Equal(int32(1)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.FailureThreshold).To(Equal(int32(10)))

			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.InitialDelaySeconds).To(Equal(int32(10)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.PeriodSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.SuccessThreshold).To(Equal(int32(1)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(10)))

			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.InitialDelaySeconds).To(Equal(int32(60)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.TimeoutSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.PeriodSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.SuccessThreshold).To(Equal(int32(1)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.FailureThreshold).To(Equal(int32(5)))
		})

		It("should have use probes timeouts and thresholds as in given config only for single value change", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
				Probes: &opensearchv1.ProbesConfig{
					Liveness: &opensearchv1.ProbeConfig{
						FailureThreshold: 15,
					},
					Startup: &opensearchv1.CommandProbeConfig{
						FailureThreshold: 11,
					},
					Readiness: &opensearchv1.CommandProbeConfig{
						FailureThreshold: 9,
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.InitialDelaySeconds).To(Equal(int32(10)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.TimeoutSeconds).To(Equal(int32(5)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.PeriodSeconds).To(Equal(int32(20)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.SuccessThreshold).To(Equal(int32(1)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.FailureThreshold).To(Equal(int32(15)))

			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.InitialDelaySeconds).To(Equal(int32(10)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.PeriodSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.SuccessThreshold).To(Equal(int32(1)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(11)))

			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.InitialDelaySeconds).To(Equal(int32(60)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.TimeoutSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.PeriodSeconds).To(Equal(int32(30)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.SuccessThreshold).To(Equal(int32(1)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.FailureThreshold).To(Equal(int32(9)))
		})

		It("should have use probes timeouts and thresholds as in given config only for all values changed", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
				Probes: &opensearchv1.ProbesConfig{
					Liveness: &opensearchv1.ProbeConfig{
						InitialDelaySeconds: 12,
						TimeoutSeconds:      6,
						PeriodSeconds:       25,
						SuccessThreshold:    2,
						FailureThreshold:    15,
					},
					Startup: &opensearchv1.CommandProbeConfig{
						InitialDelaySeconds: 14,
						TimeoutSeconds:      7,
						PeriodSeconds:       27,
						SuccessThreshold:    3,
						FailureThreshold:    11,
					},
					Readiness: &opensearchv1.CommandProbeConfig{
						InitialDelaySeconds: 65,
						TimeoutSeconds:      34,
						PeriodSeconds:       33,
						SuccessThreshold:    4,
						FailureThreshold:    9,
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.InitialDelaySeconds).To(Equal(int32(12)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.TimeoutSeconds).To(Equal(int32(6)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.PeriodSeconds).To(Equal(int32(25)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.SuccessThreshold).To(Equal(int32(2)))
			Expect(result.Spec.Template.Spec.Containers[0].LivenessProbe.FailureThreshold).To(Equal(int32(15)))

			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.InitialDelaySeconds).To(Equal(int32(14)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds).To(Equal(int32(7)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.PeriodSeconds).To(Equal(int32(27)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.SuccessThreshold).To(Equal(int32(3)))
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold).To(Equal(int32(11)))

			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.InitialDelaySeconds).To(Equal(int32(65)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.TimeoutSeconds).To(Equal(int32(34)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.PeriodSeconds).To(Equal(int32(33)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.SuccessThreshold).To(Equal(int32(4)))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.FailureThreshold).To(Equal(int32(9)))
		})
	})

	When("Using custom command for OpenSearch probes", func() {
		It("should have default command when not set", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "curl -k -u \"$(cat /mnt/admin-credentials/username):$(cat /mnt/admin-credentials/password)\" --silent --fail 'http://localhost:9200'"}))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "curl -k -u \"$(cat /mnt/admin-credentials/username):$(cat /mnt/admin-credentials/password)\" --silent --fail 'http://localhost:9200'"}))
		})

		It("should have custom command when set", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"search"},
				Probes: &opensearchv1.ProbesConfig{
					Startup: &opensearchv1.CommandProbeConfig{
						Command: []string{"/bin/bash", "-c", "echo 'startup'"},
					},
					Readiness: &opensearchv1.CommandProbeConfig{
						Command: []string{"/bin/bash", "-c", "echo 'ready'"},
					},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "echo 'startup'"}))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "echo 'ready'"}))
		})
	})

	When("operatorClientCert is set", func() {
		certVolume := corev1.Volume{
			Name: "operator-client-cert",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: "client-cert"},
			},
		}
		certMount := corev1.VolumeMount{Name: "operator-client-cert", MountPath: "/mnt/operator-client-cert"}
		withClientCert := func(httpTls bool) opensearchv1.OpenSearchCluster {
			clusterObject := ClusterDescWithVersion("2.7.0")
			clusterObject.Spec.Security = &opensearchv1.Security{
				Config: &opensearchv1.SecurityConfig{
					OperatorClientCert: corev1.LocalObjectReference{Name: "client-cert"},
				},
				Tls: &opensearchv1.TlsConfig{
					Http: &opensearchv1.TlsConfigHttp{Enabled: &httpTls},
				},
			}
			return clusterObject
		}
		nodePool := opensearchv1.NodePool{
			Component: "masters",
			Roles:     []string{"cluster_manager"},
		}

		It("should mount the cert and use it instead of basic auth in default probes", func() {
			clusterObject := withClientCert(true)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			expected := []string{"/bin/bash", "-c", "curl -k --cert /mnt/operator-client-cert/tls.crt --key /mnt/operator-client-cert/tls.key --silent --fail 'https://localhost:9200'"}
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.Exec.Command).To(Equal(expected))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.Exec.Command).To(Equal(expected))
			Expect(result.Spec.Template.Spec.Volumes).To(ContainElement(certVolume))
			Expect(result.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(certMount))
		})

		It("should keep basic auth and not mount the cert when HTTP TLS is disabled", func() {
			clusterObject := withClientCert(false)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			expected := []string{"/bin/bash", "-c", "curl -k -u \"$(cat /mnt/admin-credentials/username):$(cat /mnt/admin-credentials/password)\" --silent --fail 'http://localhost:9200'"}
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.Exec.Command).To(Equal(expected))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.Exec.Command).To(Equal(expected))
			Expect(result.Spec.Template.Spec.Volumes).NotTo(ContainElement(certVolume))
			Expect(result.Spec.Template.Spec.Containers[0].VolumeMounts).NotTo(ContainElement(certMount))
		})

		It("should keep a custom probe command and still mount the cert", func() {
			clusterObject := withClientCert(true)
			customPool := nodePool
			customPool.Probes = &opensearchv1.ProbesConfig{
				Startup: &opensearchv1.CommandProbeConfig{
					Command: []string{"/bin/bash", "-c", "echo 'startup'"},
				},
				Readiness: &opensearchv1.CommandProbeConfig{
					Command: []string{"/bin/bash", "-c", "echo 'ready'"},
				},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, customPool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "echo 'startup'"}))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "echo 'ready'"}))
			Expect(result.Spec.Template.Spec.Volumes).To(ContainElement(certVolume))
			Expect(result.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(certMount))
		})
	})

	When("HTTP TLS is disabled", func() {
		It("should use http protocol in URLForCluster", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			enabled := false
			clusterObject.Spec.Security = &opensearchv1.Security{
				Tls: &opensearchv1.TlsConfig{
					Http: &opensearchv1.TlsConfigHttp{
						Enabled: &enabled,
					},
				},
			}
			clusterObject.Spec.General.ServiceName = "opensearch"
			clusterObject.Namespace = "default"
			clusterObject.Spec.General.HttpPort = 9200

			actualUrl := URLForCluster(&clusterObject)
			Expect(actualUrl).To(ContainSubstring("http://"))
			Expect(actualUrl).NotTo(ContainSubstring("https://"))
		})

		It("should use http protocol in probe commands", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			enabled := false
			clusterObject.Spec.Security = &opensearchv1.Security{
				Tls: &opensearchv1.TlsConfig{
					Http: &opensearchv1.TlsConfigHttp{
						Enabled: &enabled,
					},
				},
			}
			nodePool := opensearchv1.NodePool{
				Component: "masters",
				Roles:     []string{"cluster_manager"},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(result.Spec.Template.Spec.Containers[0].StartupProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "curl -k -u \"$(cat /mnt/admin-credentials/username):$(cat /mnt/admin-credentials/password)\" --silent --fail 'http://localhost:9200'"}))
			Expect(result.Spec.Template.Spec.Containers[0].ReadinessProbe.ProbeHandler.Exec.Command).
				To(Equal([]string{"/bin/bash", "-c", "curl -k -u \"$(cat /mnt/admin-credentials/username):$(cat /mnt/admin-credentials/password)\" --silent --fail 'http://localhost:9200'"}))
		})

		It("should use http scheme in ServiceMonitor", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			clusterObject.Name = "test-cluster"
			clusterObject.Namespace = "default"
			enabled := false
			clusterObject.Spec.Security = &opensearchv1.Security{
				Tls: &opensearchv1.TlsConfig{
					Http: &opensearchv1.TlsConfigHttp{
						Enabled: &enabled,
					},
				},
			}
			clusterObject.Spec.General.Monitoring.Enable = true
			clusterObject.Spec.General.Monitoring.ScrapeInterval = "30s"

			result := NewServiceMonitor(&clusterObject)
			Expect(result.Spec.Endpoints[0].Scheme).To(Equal("http"))
		})

		It("should not set BearerTokenFile when BasicAuth is configured", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			clusterObject.Name = "test-cluster"
			clusterObject.Namespace = "default"
			clusterObject.Spec.General.Monitoring.Enable = true
			clusterObject.Spec.General.Monitoring.ScrapeInterval = "30s"

			result := NewServiceMonitor(&clusterObject)
			Expect(result.Spec.Endpoints[0].BasicAuth).ToNot(BeNil())
			Expect(result.Spec.Endpoints[0].BearerTokenFile).To(BeEmpty()) //nolint:staticcheck // SA1019 intentionally testing deprecated field is not set
		})

		It("should propagate relabelings and metric relabelings to the ServiceMonitor endpoint", func() {
			clusterObject := ClusterDescWithVersion("2.7.0")
			clusterObject.Name = "test-cluster"
			clusterObject.Namespace = "default"
			clusterObject.Spec.General.ServiceName = "test-cluster"
			clusterObject.Spec.General.Monitoring.Enable = true
			clusterObject.Spec.General.Monitoring.ScrapeInterval = "30s"

			clusterObject.Spec.General.Monitoring.Relabelings = []monitoring.RelabelConfig{
				{
					SourceLabels: []monitoring.LabelName{"pod"},
					Regex:        "test-cluster-masters-.*",
					Action:       "drop",
				},
				{
					SourceLabels: []monitoring.LabelName{"__meta_kubernetes_pod_label_app"},
					Regex:        "(.+)",
					Action:       "replace",
					TargetLabel:  "app",
				},
			}
			clusterObject.Spec.General.Monitoring.MetricRelabelings = []monitoring.RelabelConfig{
				{
					SourceLabels: []monitoring.LabelName{"__name__"},
					Regex:        "jvm_(.+)",
					Action:       "keep",
				},
				{
					SourceLabels: []monitoring.LabelName{"__name__", "pod"},
					Regex:        "(opensearch_cluster_.*);test-cluster-masters-.*",
					Action:       "drop",
				},
			}

			result := NewServiceMonitor(&clusterObject)

			Expect(result.Spec.Endpoints).To(HaveLen(1))
			Expect(result.Spec.Endpoints[0].RelabelConfigs).To(Equal(clusterObject.Spec.General.Monitoring.Relabelings))
			Expect(result.Spec.Endpoints[0].MetricRelabelConfigs).To(Equal(clusterObject.Spec.General.Monitoring.MetricRelabelings))
		})
	})

	When("Configuring InitHelper Resources", func() {
		It("should propagate Resources to all init containers", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.InitHelper = opensearchv1.InitHelperConfig{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			}
			nodePoolSts := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			for _, container := range nodePoolSts.Spec.Template.Spec.InitContainers {
				Expect(container.Resources).To(Equal(clusterObject.Spec.InitHelper.Resources))
			}
			bootstrapPod := NewBootstrapPod(&clusterObject, nil, nil)
			for _, container := range bootstrapPod.Spec.InitContainers {
				Expect(container.Resources).To(Equal(clusterObject.Spec.InitHelper.Resources))
			}
		})
	})

	When("Configuring Security Config UpdateJob Resources", func() {
		It("should propagate Resources to the Security Config UpdateJob", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.Security = &opensearchv1.Security{
				Config: &opensearchv1.SecurityConfig{
					UpdateJob: opensearchv1.SecurityUpdateJobConfig{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
							},
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
						},
					},
				},
			}

			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "dummy", "", "dummy", nil, nil)
			Expect(job.Spec.Template.Spec.Containers[0].Resources).To(Equal(clusterObject.Spec.Security.Config.UpdateJob.Resources))
		})

		It("should propagate Resources to the Security Config UpdateJob if partially configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.Security = &opensearchv1.Security{
				Config: &opensearchv1.SecurityConfig{
					UpdateJob: opensearchv1.SecurityUpdateJobConfig{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							},
						},
					},
				},
			}

			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "dummy", "", "dummy", nil, nil)
			Expect(job.Spec.Template.Spec.Containers[0].Resources).To(Equal(clusterObject.Spec.Security.Config.UpdateJob.Resources))
		})

		It("should mount admin cert as a secret volume when no separate CA secret is configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "admin-cert", "", "dummy", nil, nil)

			adminVolume := job.Spec.Template.Spec.Volumes[0]
			Expect(adminVolume.Name).To(Equal("admin-cert"))
			Expect(adminVolume.Secret).ToNot(BeNil())
			Expect(adminVolume.Secret.SecretName).To(Equal("admin-cert"))
			Expect(adminVolume.Projected).To(BeNil())
		})

		It("should project CA cert into admin-cert mount when configured separately", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "admin-cert", "http-ca", "dummy", nil, nil)

			adminVolume := job.Spec.Template.Spec.Volumes[0]
			Expect(adminVolume.Name).To(Equal("admin-cert"))
			Expect(adminVolume.Projected).ToNot(BeNil())
			Expect(adminVolume.Projected.Sources).To(HaveLen(2))
			Expect(adminVolume.Projected.Sources[0].Secret).ToNot(BeNil())
			Expect(adminVolume.Projected.Sources[0].Secret.Name).To(Equal("admin-cert"))
			Expect(adminVolume.Projected.Sources[0].Secret.Items).To(ConsistOf(
				corev1.KeyToPath{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
				corev1.KeyToPath{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
			))
			Expect(adminVolume.Projected.Sources[1].Secret).ToNot(BeNil())
			Expect(adminVolume.Projected.Sources[1].Secret.Name).To(Equal("http-ca"))
			Expect(adminVolume.Projected.Sources[1].Secret.Items).To(ConsistOf(
				corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"},
			))
		})
	})

	When("configuring hostNetwork for the cluster", func() {
		It("should set hostNetwork on the statefulset pods when enabled", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.HostNetwork = true
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.HostNetwork).To(BeTrue())
		})

		It("should not set hostNetwork on the statefulset pods when disabled", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.HostNetwork = false
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.HostNetwork).To(BeFalse())
		})

		It("should set hostNetwork on the bootstrap pod when enabled", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.HostNetwork = true

			pod := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(pod.Spec.HostNetwork).To(BeTrue())
		})

		It("should not set hostNetwork on the bootstrap pod when disabled", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.HostNetwork = false

			pod := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(pod.Spec.HostNetwork).To(BeFalse())
		})

		It("should set hostNetwork on the securityconfig update job when enabled", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.HostNetwork = true

			job := NewSecurityconfigUpdateJob(&clusterObject, "foobar", "foobar", "foobar", "", "admin-cert", "", "cmd", nil, nil)
			Expect(job.Spec.Template.Spec.HostNetwork).To(BeTrue())
		})

		It("should leave retries of failed securityconfig update jobs to the operator and enforce a deadline", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")

			job := NewSecurityconfigUpdateJob(&clusterObject, "foobar", "foobar", "foobar", "", "admin-cert", "", "cmd", nil, nil)
			// The securityconfig reconciler re-creates a failed job with its own
			// exponential backoff; a Job-level second pod would only re-run
			// securityadmin.sh with the same input.
			Expect(*job.Spec.BackoffLimit).To(Equal(int32(0)))
			Expect(*job.Spec.ActiveDeadlineSeconds).To(Equal(int64(2400)))
			Expect(job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		})
	})

	When("configuring persistentVolumeClaimRetentionPolicy for the cluster", func() {
		It("should set the retention policy on the statefulset when configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
				WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			}
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy).NotTo(BeNil())
			Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(appsv1.DeletePersistentVolumeClaimRetentionPolicyType))
			Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
		})

		It("should not set the retention policy on the statefulset when not configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy).To(BeNil())
		})
	})

	When("Configuring Security Config UpdateJob Tolerations", func() {
		It("should propagate Tolerations to the Security Config UpdateJob", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			tolerations := []corev1.Toleration{
				{
					Key:      "dedicated",
					Operator: corev1.TolerationOpEqual,
					Value:    "opensearch",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			}
			clusterObject.Spec.Security = &opensearchv1.Security{
				Config: &opensearchv1.SecurityConfig{
					UpdateJob: opensearchv1.SecurityUpdateJobConfig{
						Tolerations: tolerations,
					},
				},
			}

			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "dummy", "", "dummy", nil, nil)
			Expect(job.Spec.Template.Spec.Tolerations).To(Equal(tolerations))
		})

		It("should propagate NodeSelector to the Security Config UpdateJob", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			nodeSelector := map[string]string{
				"disktype": "ssd",
			}
			clusterObject.Spec.Security = &opensearchv1.Security{
				Config: &opensearchv1.SecurityConfig{
					UpdateJob: opensearchv1.SecurityUpdateJobConfig{
						NodeSelector: nodeSelector,
					},
				},
			}

			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "dummy", "", "dummy", nil, nil)
			Expect(job.Spec.Template.Spec.NodeSelector).To(Equal(nodeSelector))
		})

		It("should propagate Affinity to the Security Config UpdateJob", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			affinity := &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "topology.kubernetes.io/zone",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{"us-east-1a"},
									},
								},
							},
						},
					},
				},
			}
			clusterObject.Spec.Security = &opensearchv1.Security{
				Config: &opensearchv1.SecurityConfig{
					UpdateJob: opensearchv1.SecurityUpdateJobConfig{
						Affinity: affinity,
					},
				},
			}

			job := NewSecurityconfigUpdateJob(&clusterObject, "dummy", "dummy", "dummy", "", "dummy", "", "dummy", nil, nil)
			Expect(job.Spec.Template.Spec.Affinity).To(Equal(affinity))
		})
	})

	When("configuring a host alias for the cluster", func() {
		It("should configure the host alias for the statefulset and bootstrap pods", func() {
			hostNames := []string{"dummy.com"}
			hostAlias := corev1.HostAlias{
				IP:        "3.5.7.9",
				Hostnames: hostNames,
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = "foobar"
			clusterObject.Name = "foobar"
			clusterObject.Spec.General.HostAliases = []corev1.HostAlias{hostAlias}
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.HostAliases).To(Equal([]corev1.HostAlias{hostAlias}))

			pod := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(pod.Spec.HostAliases).To(Equal([]corev1.HostAlias{hostAlias}))
		})
		It("should overwrite the host alias for the bootstrap pods", func() {
			hostNames := []string{"dummy.com"}
			hostAlias := corev1.HostAlias{
				IP:        "3.5.7.9",
				Hostnames: hostNames,
			}
			bootstrapHostNames := []string{"bootstrap.dummy.com"}
			bootstrapHostAlias := corev1.HostAlias{
				IP:        "3.5.7.10",
				Hostnames: bootstrapHostNames,
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = "foobar"
			clusterObject.Name = "foobar"
			clusterObject.Spec.General.HostAliases = []corev1.HostAlias{hostAlias}
			clusterObject.Spec.Bootstrap.HostAliases = []corev1.HostAlias{bootstrapHostAlias}
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.HostAliases).To(Equal([]corev1.HostAlias{hostAlias}))

			pod := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(pod.Spec.HostAliases).To(Equal([]corev1.HostAlias{bootstrapHostAlias}))
		})
		It("should set the host alias for the bootstrap pods without hostAlias defined in opensearch pods", func() {
			bootstrapHostNames := []string{"bootstrap.dummy.com"}
			bootstrapHostAlias := corev1.HostAlias{
				IP:        "3.5.7.10",
				Hostnames: bootstrapHostNames,
			}
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Namespace = "foobar"
			clusterObject.Name = "foobar"
			clusterObject.Spec.Bootstrap.HostAliases = []corev1.HostAlias{bootstrapHostAlias}
			nodePool := opensearchv1.NodePool{
				Replicas:  3,
				Component: "masters",
				Roles:     []string{"cluster_manager", "data"},
			}
			clusterObject.Spec.NodePools = append(clusterObject.Spec.NodePools, nodePool)

			sts := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			Expect(sts.Spec.Template.Spec.HostAliases).To(BeNil())

			pod := NewBootstrapPod(&clusterObject, nil, nil)
			Expect(pod.Spec.HostAliases).To(Equal([]corev1.HostAlias{bootstrapHostAlias}))
		})
	})

	When("configuring node attributes from node labels", func() {
		clusterWithAttributes := func() opensearchv1.OpenSearchCluster {
			clusterObject := ClusterDescWithVersion("2.2.1")
			clusterObject.Spec.General.NodeAttributes = []opensearchv1.NodeAttribute{
				{Name: "zone", NodeLabel: "topology.kubernetes.io/zone"},
			}
			return clusterObject
		}

		findContainer := func(containers []corev1.Container, name string) *corev1.Container {
			for i := range containers {
				if containers[i].Name == name {
					return &containers[i]
				}
			}
			return nil
		}

		It("should not touch pods when no attributes are configured", func() {
			clusterObject := ClusterDescWithVersion("2.2.1")
			sts := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			Expect(findContainer(sts.Spec.Template.Spec.InitContainers, nodeAttributesVolumeName)).To(BeNil())
			for _, v := range sts.Spec.Template.Spec.Volumes {
				Expect(v.Name).NotTo(Equal(nodeAttributesVolumeName))
			}
		})

		It("should add the init container, shared volume and mount to the node pool STS", func() {
			clusterObject := clusterWithAttributes()
			sts := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)

			initContainer := findContainer(sts.Spec.Template.Spec.InitContainers, nodeAttributesVolumeName)
			Expect(initContainer).NotTo(BeNil())
			Expect(initContainer.Env).To(ContainElement(corev1.EnvVar{
				Name:      "NODE_NAME",
				ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "spec.nodeName"}},
			}))
			// The init container must reference the requested label and write the
			// matching placeholder variable, while logging the resolved mapping.
			Expect(initContainer.Command[2]).To(ContainSubstring("topology.kubernetes.io/zone"))
			Expect(initContainer.Command[2]).To(ContainSubstring(helpers.NodeAttributeEnvVar("zone")))
			Expect(initContainer.Command[2]).To(ContainSubstring("node-attributes: node.attr.zone from node label topology.kubernetes.io/zone -> " + helpers.NodeAttributeEnvVar("zone")))

			Expect(sts.Spec.Template.Spec.Volumes).To(ContainElement(nodeAttributesVolume()))
			Expect(sts.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(nodeAttributesVolumeMount(&clusterObject)))
		})

		It("should source the attributes file before the OpenSearch entrypoint", func() {
			clusterObject := clusterWithAttributes()
			sts := NewSTSForNodePool("foobar", &clusterObject, opensearchv1.NodePool{}, "foobar", nil, nil)
			command := sts.Spec.Template.Spec.Containers[0].Command
			Expect(command[len(command)-1]).To(ContainSubstring(". /usr/share/opensearch/config/node-attributes/attributes.env && ./opensearch-docker-entrypoint.sh"))
		})

		It("should wire the same mechanism into the bootstrap pod", func() {
			clusterObject := clusterWithAttributes()
			pod := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(findContainer(pod.Spec.InitContainers, nodeAttributesVolumeName)).NotTo(BeNil())
			Expect(pod.Spec.Volumes).To(ContainElement(nodeAttributesVolume()))
			command := pod.Spec.Containers[0].Command
			Expect(command[len(command)-1]).To(ContainSubstring(". /usr/share/opensearch/config/node-attributes/attributes.env && ./opensearch-docker-entrypoint.sh"))
		})

		It("should bind the managed ServiceAccount to the shared node-attributes ClusterRole", func() {
			clusterObject := clusterWithAttributes()
			clusterObject.Name = "mycluster"
			clusterObject.Namespace = "myns"

			sa := NodeAttributesManagedServiceAccount(&clusterObject)
			Expect(sa.Name).To(Equal("mycluster-node-attributes"))
			Expect(sa.Namespace).To(Equal("myns"))

			crb := NodeAttributesClusterRoleBinding(&clusterObject)
			// Binding name is per-cluster (namespace embedded) to avoid collisions.
			Expect(crb.Name).To(Equal("mycluster-myns-node-attributes"))
			Expect(crb.Name).To(Equal(NodeAttributesClusterRoleBindingName(&clusterObject)))
			// It must reference the shared, chart-managed ClusterRole, never a
			// per-cluster one, so the operator needs no ClusterRole create rights.
			Expect(crb.RoleRef.Kind).To(Equal("ClusterRole"))
			Expect(crb.RoleRef.Name).To(Equal(NodeAttributesClusterRoleName))
			Expect(NodeAttributesClusterRoleName).To(Equal("opensearch-node-attributes"))
			Expect(crb.Subjects).To(HaveLen(1))
			Expect(crb.Subjects[0].Kind).To(Equal("ServiceAccount"))
			Expect(crb.Subjects[0].Name).To(Equal("mycluster-node-attributes"))
			Expect(crb.Subjects[0].Namespace).To(Equal("myns"))
		})
	})
})

func networkPolicyPortValues(ports []networkingv1.NetworkPolicyPort) []int32 {
	values := make([]int32, 0, len(ports))
	for _, port := range ports {
		if port.Port != nil {
			values = append(values, port.Port.IntVal)
		}
	}
	return values
}

func findIngressRule(rules []networkingv1.NetworkPolicyIngressRule, match func(networkingv1.NetworkPolicyPeer) bool) *networkingv1.NetworkPolicyIngressRule {
	for i, rule := range rules {
		for _, peer := range rule.From {
			if match(peer) {
				return &rules[i]
			}
		}
	}
	return nil
}

var _ = Describe("NetworkPolicy builder", func() {
	clusterName := "np-cluster"
	namespace := "np-ns"

	baseCluster := func() opensearchv1.OpenSearchCluster {
		return opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
			Spec: opensearchv1.ClusterSpec{
				General: opensearchv1.GeneralConfig{
					HttpPort:    9200,
					ServiceName: clusterName,
				},
			},
		}
	}

	It("should return an empty policy when the feature is disabled", func() {
		cr := baseCluster()
		result := NewNetworkPolicyForCR(&cr)
		Expect(result.Name).To(Equal(clusterName + "-network-policy"))
		Expect(result.Namespace).To(Equal(namespace))
		Expect(result.Spec.Ingress).To(BeEmpty())
		Expect(result.Spec.PodSelector.MatchLabels).To(BeEmpty())
		Expect(result.Spec.PolicyTypes).To(BeEmpty())
	})

	It("should return an empty policy when the field is omitted", func() {
		cr := opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		}
		result := NewNetworkPolicyForCR(&cr)
		Expect(result.Spec.Ingress).To(BeEmpty())
	})

	It("should select cluster pods and allow intra-cluster, dashboards, and extra ingress", func() {
		GinkgoT().Setenv(helpers.PodNamespaceEnvVariable, "operator-ns")
		extraPeer := networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"team": "observability"},
			},
			PodSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "prometheus"},
			},
		}
		cr := baseCluster()
		cr.Spec.General.HttpPort = 19200
		cr.Spec.General.NetworkPolicy = opensearchv1.NetworkPolicyConfig{
			Enable:       true,
			ExtraIngress: []networkingv1.NetworkPolicyPeer{extraPeer},
		}

		result := NewNetworkPolicyForCR(&cr)
		Expect(result.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(helpers.ClusterLabel, clusterName))
		Expect(result.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeIngress}))
		Expect(result.Spec.Ingress).To(HaveLen(5))

		intra := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.PodSelector != nil && peer.PodSelector.MatchLabels[helpers.ClusterLabel] == clusterName
		})
		Expect(intra).NotTo(BeNil())
		Expect(networkPolicyPortValues(intra.Ports)).To(Equal([]int32{19200, 9300, 9600, 9650}))

		dashboards := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.PodSelector != nil && peer.PodSelector.MatchLabels["opensearch.cluster.dashboards"] == clusterName
		})
		Expect(dashboards).NotTo(BeNil())
		Expect(networkPolicyPortValues(dashboards.Ports)).To(Equal([]int32{19200}))

		operator := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == "operator-ns"
		})
		Expect(operator).NotTo(BeNil())
		Expect(networkPolicyPortValues(operator.Ports)).To(Equal([]int32{19200}))

		extra := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels["team"] == "observability"
		})
		Expect(extra).NotTo(BeNil())
		Expect(extra.From).To(Equal([]networkingv1.NetworkPolicyPeer{extraPeer}))
		Expect(networkPolicyPortValues(extra.Ports)).To(Equal([]int32{19200, 9300, 9600, 9650}))
	})

	DescribeTable("should allow the security config update Job only on the HTTP port",
		func(httpPort, expectedPort int32) {
			GinkgoT().Setenv(helpers.PodNamespaceEnvVariable, "operator-ns")
			cr := baseCluster()
			cr.Spec.General.Version = "2.2.1"
			cr.Spec.General.HttpPort = httpPort
			cr.Spec.General.NetworkPolicy.Enable = true
			cr.Spec.General.Grpc = &opensearchv1.GrpcConfig{Enable: true, Port: "9400"}
			job := NewSecurityconfigUpdateJob(&cr, clusterName+"-securityconfig-update", namespace, "checksum", "", "admin-cert", "", "cmd", nil, nil)

			result := NewNetworkPolicyForCR(&cr)
			rule := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
				return peer.PodSelector != nil && peer.PodSelector.MatchLabels[helpers.JobLabel] == job.Name
			})
			Expect(rule).NotTo(BeNil())
			Expect(rule.From).To(HaveLen(1))
			peer := rule.From[0]
			Expect(peer.NamespaceSelector).To(BeNil())
			Expect(peer.IPBlock).To(BeNil())
			selector, err := metav1.LabelSelectorAsSelector(peer.PodSelector)
			Expect(err).NotTo(HaveOccurred())
			Expect(selector.Matches(labels.Set(job.Spec.Template.Labels))).To(BeTrue())
			Expect(selector.Matches(labels.Set{helpers.JobLabel: "other-cluster-securityconfig-update"})).To(BeFalse())
			Expect(selector.Matches(labels.Set{})).To(BeFalse())
			Expect(networkPolicyPortValues(rule.Ports)).To(Equal([]int32{expectedPort}))
			Expect(rule.Ports[0].Protocol).To(Equal(ptr.To(corev1.ProtocolTCP)))
			Expect(rule.Ports[0].EndPort).To(BeNil())
		},
		Entry("with an omitted HTTP port", int32(0), int32(9200)),
		Entry("with the default HTTP port", int32(9200), int32(9200)),
		Entry("with a custom HTTP port", int32(19200), int32(19200)),
	)

	It("should include the gRPC port only when gRPC is enabled", func() {
		cr := baseCluster()
		cr.Spec.General.NetworkPolicy.Enable = true
		result := NewNetworkPolicyForCR(&cr)
		intra := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.PodSelector != nil && peer.PodSelector.MatchLabels[helpers.ClusterLabel] == clusterName
		})
		Expect(intra).NotTo(BeNil())
		Expect(networkPolicyPortValues(intra.Ports)).NotTo(ContainElement(int32(9400)))

		cr.Spec.General.Grpc = &opensearchv1.GrpcConfig{Enable: true, Port: "9400-9500"}
		result = NewNetworkPolicyForCR(&cr)
		intra = findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.PodSelector != nil && peer.PodSelector.MatchLabels[helpers.ClusterLabel] == clusterName
		})
		Expect(intra).NotTo(BeNil())
		Expect(networkPolicyPortValues(intra.Ports)).To(Equal([]int32{9200, 9300, 9600, 9650, 9400}))
	})

	It("should skip the operator rule when the operator namespace cannot be determined", func() {
		GinkgoT().Setenv(helpers.PodNamespaceEnvVariable, "")
		cr := baseCluster()
		cr.Spec.General.NetworkPolicy.Enable = true
		result := NewNetworkPolicyForCR(&cr)
		Expect(result.Spec.Ingress).To(HaveLen(3))
		operator := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.NamespaceSelector != nil
		})
		Expect(operator).To(BeNil())
	})
})

func envValue(container corev1.Container, name string) string {
	for _, env := range container.Env {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func containerPortsByName(container corev1.Container) map[string]int32 {
	ports := map[string]int32{}
	for _, port := range container.Ports {
		ports[port.Name] = port.ContainerPort
	}
	return ports
}

var _ = Describe("Node pool ports", func() {
	clusterName := "ports-cluster"

	newCluster := func(pools ...opensearchv1.NodePool) opensearchv1.OpenSearchCluster {
		return opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: "ports-ns"},
			Spec: opensearchv1.ClusterSpec{
				General: opensearchv1.GeneralConfig{
					Version:     "2.19.0",
					HttpPort:    9200,
					ServiceName: clusterName,
				},
				NodePools: pools,
			},
		}
	}
	masters := opensearchv1.NodePool{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}}
	data := opensearchv1.NodePool{Component: "data", Replicas: 3, Roles: []string{"data"}}
	discovery := clusterName + "-discovery"

	It("should keep the default pod template when no ports are overridden", func() {
		cr := newCluster(masters, data)
		container := NewSTSForNodePool("admin", &cr, data, "checksum", nil, nil).Spec.Template.Spec.Containers[0]

		Expect(containerPortsByName(container)).To(Equal(map[string]int32{"http": 9200, "transport": 9300}))
		Expect(envValue(container, "discovery.seed_hosts")).To(Equal(discovery))
		Expect(container.Env).NotTo(ContainElement(HaveField("Name", "transport.port")))

		Expect(NewServiceForCR(&cr).Spec.Ports[0].TargetPort).To(Equal(intstr.FromInt32(9200)))
		Expect(NewServiceForCR(&cr).Spec.Ports[1].TargetPort).To(Equal(intstr.FromInt32(9300)))
	})

	It("should configure the node pool ports on the statefulset", func() {
		pool := data
		pool.HttpPort = 9201
		pool.TransportPort = 9301
		cr := newCluster(masters, pool)
		container := NewSTSForNodePool("admin", &cr, pool, "checksum", nil, nil).Spec.Template.Spec.Containers[0]

		Expect(containerPortsByName(container)).To(Equal(map[string]int32{"http": 9201, "transport": 9301}))
		Expect(envValue(container, "http.port")).To(Equal("9201"))
		Expect(envValue(container, "transport.port")).To(Equal("9301"))
		Expect(container.LivenessProbe.TCPSocket.Port.IntVal).To(Equal(int32(9201)))
		Expect(container.ReadinessProbe.Exec.Command[2]).To(ContainSubstring("://localhost:9201'"))
		// The data pool must reach the cluster managers, which listen on the default port.
		Expect(envValue(container, "discovery.seed_hosts")).To(Equal(discovery + ":9300"))

		mastersContainer := NewSTSForNodePool("admin", &cr, masters, "checksum", nil, nil).Spec.Template.Spec.Containers[0]
		Expect(envValue(mastersContainer, "discovery.seed_hosts")).To(Equal(discovery))
		Expect(mastersContainer.Env).NotTo(ContainElement(HaveField("Name", "transport.port")))
	})

	It("should list every cluster manager transport port as seed host", func() {
		poolA := masters
		poolB := opensearchv1.NodePool{Component: "masters-b", Replicas: 2, Roles: []string{"cluster_manager", "data"}, TransportPort: 9301}
		cr := newCluster(poolA, poolB)

		expected := discovery + ":9300," + discovery + ":9301"
		for _, pool := range []opensearchv1.NodePool{poolA, poolB} {
			container := NewSTSForNodePool("admin", &cr, pool, "checksum", nil, nil).Spec.Template.Spec.Containers[0]
			Expect(envValue(container, "discovery.seed_hosts")).To(Equal(expected))
		}
		bootstrap := NewBootstrapPod(&cr, nil, nil).Spec.Containers[0]
		Expect(envValue(bootstrap, "discovery.seed_hosts")).To(Equal(expected))
	})

	It("should apply the cluster transport port to the bootstrap pod and services", func() {
		cr := newCluster(masters, data)
		cr.Spec.General.TransportPort = 9400

		bootstrap := NewBootstrapPod(&cr, nil, nil).Spec.Containers[0]
		Expect(containerPortsByName(bootstrap)).To(Equal(map[string]int32{"http": 9200, "transport": 9400}))
		Expect(envValue(bootstrap, "transport.port")).To(Equal("9400"))
		Expect(envValue(bootstrap, "discovery.seed_hosts")).To(Equal(discovery))

		container := NewSTSForNodePool("admin", &cr, data, "checksum", nil, nil).Spec.Template.Spec.Containers[0]
		Expect(envValue(container, "transport.port")).To(Equal("9400"))
		Expect(envValue(container, "discovery.seed_hosts")).To(Equal(discovery))

		Expect(NewDiscoveryServiceForCR(&cr).Spec.Ports[0].Port).To(Equal(int32(9400)))
		Expect(NewServiceForCR(&cr).Spec.Ports[1].Port).To(Equal(int32(9400)))
		Expect(NewHeadlessServiceForNodePool(&cr, &data).Spec.Ports[1].Port).To(Equal(int32(9400)))
	})

	It("should route the shared services to the named container ports when pools differ", func() {
		pool := data
		pool.HttpPort = 9201
		pool.TransportPort = 9301
		cr := newCluster(masters, pool)

		clusterService := NewServiceForCR(&cr)
		Expect(clusterService.Spec.Ports[0].Port).To(Equal(int32(9200)))
		Expect(clusterService.Spec.Ports[0].TargetPort).To(Equal(intstr.FromString("http")))
		Expect(clusterService.Spec.Ports[1].Port).To(Equal(int32(9300)))
		Expect(clusterService.Spec.Ports[1].TargetPort).To(Equal(intstr.FromString("transport")))
		Expect(NewNodePortService(&cr).Spec.Ports[0].TargetPort).To(Equal(intstr.FromString("http")))
		Expect(NewDiscoveryServiceForCR(&cr).Spec.Ports[0].TargetPort).To(Equal(intstr.FromString("transport")))

		headless := NewHeadlessServiceForNodePool(&cr, &pool)
		Expect(headless.Spec.Ports[0].Port).To(Equal(int32(9201)))
		Expect(headless.Spec.Ports[0].TargetPort).To(Equal(intstr.FromInt32(9201)))
		Expect(headless.Spec.Ports[1].Port).To(Equal(int32(9301)))
		Expect(headless.Spec.Ports[1].TargetPort).To(Equal(intstr.FromInt32(9301)))
	})

	It("should allow the node pool ports in the network policy", func() {
		GinkgoT().Setenv(helpers.PodNamespaceEnvVariable, "operator-ns")
		pool := data
		pool.HttpPort = 9201
		pool.TransportPort = 9301
		other := opensearchv1.NodePool{Component: "data-b", Replicas: 1, Roles: []string{"data"}, HttpPort: 9201, TransportPort: 9302}
		cr := newCluster(masters, pool, other)
		cr.Spec.General.NetworkPolicy.Enable = true

		result := NewNetworkPolicyForCR(&cr)
		intra := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.PodSelector != nil && peer.PodSelector.MatchLabels[helpers.ClusterLabel] == clusterName
		})
		Expect(intra).NotTo(BeNil())
		Expect(networkPolicyPortValues(intra.Ports)).To(Equal([]int32{9200, 9300, 9600, 9650, 9201, 9301, 9302}))

		operator := findIngressRule(result.Spec.Ingress, func(peer networkingv1.NetworkPolicyPeer) bool {
			return peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == "operator-ns"
		})
		Expect(operator).NotTo(BeNil())
		Expect(networkPolicyPortValues(operator.Ports)).To(Equal([]int32{9200, 9201}))
	})
})
