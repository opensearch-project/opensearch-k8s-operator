package builders

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ClusterDescWithTrustedCertificates(certs ...opensearchv1.TrustedCertificate) opensearchv1.OpenSearchCluster {
	return opensearchv1.OpenSearchCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "foobar", Namespace: "default"},
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{
				Version:             "3.4.0",
				ServiceName:         "foobar",
				TrustedCertificates: certs,
			},
		},
	}
}

func findInitContainer(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

func findVolume(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

var _ = Describe("Trusted certificates", func() {
	nodePool := opensearchv1.NodePool{
		Component: "masters",
		Replicas:  3,
		Roles:     []string{"cluster_manager", "data"},
	}
	secretCert := opensearchv1.TrustedCertificate{
		Secret: &opensearchv1.TrustedCertificateSource{Name: "private-ca"},
	}
	configMapCert := opensearchv1.TrustedCertificate{
		ConfigMap: &opensearchv1.TrustedCertificateSource{Name: "ca-bundle", Key: "bundle.pem"},
	}

	When("no trusted certificates are configured", func() {
		It("does not add a truststore to the node pool", func() {
			clusterObject := ClusterDescWithTrustedCertificates()
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			Expect(findInitContainer(result.Spec.Template.Spec.InitContainers, truststoreVolumeName)).To(BeNil())
			Expect(findVolume(result.Spec.Template.Spec.Volumes, truststoreVolumeName)).To(BeNil())
		})

		It("does not add a truststore to the bootstrap pod", func() {
			clusterObject := ClusterDescWithTrustedCertificates()
			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(findInitContainer(result.Spec.InitContainers, truststoreVolumeName)).To(BeNil())
			Expect(findVolume(result.Spec.Volumes, truststoreVolumeName)).To(BeNil())
		})
	})

	When("constructing a STS for a node pool with trusted certificates", func() {
		It("imports the certificates in an init container that uses the cluster image", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert, configMapCert)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			initContainer := findInitContainer(result.Spec.Template.Spec.InitContainers, truststoreVolumeName)
			Expect(initContainer).NotTo(BeNil())
			Expect(initContainer.Image).To(Equal(result.Spec.Template.Spec.Containers[0].Image))
			Expect(initContainer.Command[0]).To(Equal("/bin/bash"))
			Expect(initContainer.Command[2]).To(ContainSubstring(`java_home="/usr/share/opensearch/jdk"`))
			Expect(initContainer.Command[2]).To(ContainSubstring("-importcert"))
			Expect(initContainer.VolumeMounts).To(ConsistOf(
				corev1.VolumeMount{Name: truststoreVolumeName, MountPath: "/tmp/truststore"},
				corev1.VolumeMount{Name: "trusted-certs-0", MountPath: "/tmp/trusted-certs/0", ReadOnly: true},
				corev1.VolumeMount{Name: "trusted-certs-1", MountPath: "/tmp/trusted-certs/1", ReadOnly: true},
			))
		})

		It("mounts the referenced Secrets and ConfigMaps", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert, configMapCert)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			secretVolume := findVolume(result.Spec.Template.Spec.Volumes, "trusted-certs-0")
			Expect(secretVolume).NotTo(BeNil())
			Expect(secretVolume.Secret).To(Equal(&corev1.SecretVolumeSource{SecretName: "private-ca"}))

			configMapVolume := findVolume(result.Spec.Template.Spec.Volumes, "trusted-certs-1")
			Expect(configMapVolume).NotTo(BeNil())
			Expect(configMapVolume.ConfigMap).To(Equal(&corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "ca-bundle"},
				Items:                []corev1.KeyToPath{{Key: "bundle.pem", Path: "bundle.pem"}},
			}))

			truststoreVolume := findVolume(result.Spec.Template.Spec.Volumes, truststoreVolumeName)
			Expect(truststoreVolume).NotTo(BeNil())
			Expect(truststoreVolume.EmptyDir).NotTo(BeNil())
		})

		It("mounts the truststore over cacerts only", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert)
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			Expect(result.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      truststoreVolumeName,
				MountPath: "/usr/share/opensearch/jdk/lib/security/cacerts",
				SubPath:   "cacerts",
				ReadOnly:  true,
			}))
		})

		It("follows a custom opensearchHome", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert)
			clusterObject.Spec.General.OpenSearchHome = "/opt/opensearch/"
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			initContainer := findInitContainer(result.Spec.Template.Spec.InitContainers, truststoreVolumeName)
			Expect(initContainer).NotTo(BeNil())
			Expect(initContainer.Command[2]).To(ContainSubstring(`java_home="/opt/opensearch/jdk"`))
			Expect(result.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(HaveField(
				"MountPath", "/opt/opensearch/jdk/lib/security/cacerts",
			)))
		})

		It("uses the security context and init helper resources of the other init containers", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert)
			runAsUser := int64(1000)
			clusterObject.Spec.General.SecurityContext = &corev1.SecurityContext{RunAsUser: &runAsUser}
			clusterObject.Spec.InitHelper.Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)

			initContainer := findInitContainer(result.Spec.Template.Spec.InitContainers, truststoreVolumeName)
			Expect(initContainer).NotTo(BeNil())
			Expect(initContainer.SecurityContext).To(Equal(clusterObject.Spec.General.SecurityContext))
			Expect(initContainer.Resources).To(Equal(clusterObject.Spec.InitHelper.Resources))
		})

		It("is accepted by the API server", func() {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "trusted-certs-sts"}}
			Expect(k8sClient.Create(context.Background(), ns)).To(Succeed())

			clusterObject := ClusterDescWithTrustedCertificates(secretCert, configMapCert)
			clusterObject.Spec.General.Keystore = []opensearchv1.KeystoreValue{
				{Secret: corev1.LocalObjectReference{Name: "credentials"}},
			}
			result := NewSTSForNodePool("foobar", &clusterObject, nodePool, "foobar", nil, nil)
			result.Namespace = ns.Name
			Expect(k8sClient.Create(context.Background(), result)).To(Succeed())
		})
	})

	When("constructing a bootstrap pod", func() {
		It("uses general.trustedCertificates by default", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert)
			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(findInitContainer(result.Spec.InitContainers, truststoreVolumeName)).NotTo(BeNil())
			Expect(findVolume(result.Spec.Volumes, "trusted-certs-0").Secret.SecretName).To(Equal("private-ca"))
			Expect(result.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name:      truststoreVolumeName,
				MountPath: "/usr/share/opensearch/jdk/lib/security/cacerts",
				SubPath:   "cacerts",
				ReadOnly:  true,
			}))
		})

		It("uses bootstrap.trustedCertificates if set", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert)
			clusterObject.Spec.Bootstrap.TrustedCertificates = []opensearchv1.TrustedCertificate{configMapCert}
			result := NewBootstrapPod(&clusterObject, nil, nil)

			Expect(findVolume(result.Spec.Volumes, "trusted-certs-0").ConfigMap.Name).To(Equal("ca-bundle"))
			Expect(findVolume(result.Spec.Volumes, "trusted-certs-1")).To(BeNil())
		})

		It("uses the bootstrap resources", func() {
			clusterObject := ClusterDescWithTrustedCertificates(secretCert)
			clusterObject.Spec.Bootstrap.Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
			}
			result := NewBootstrapPod(&clusterObject, nil, nil)

			initContainer := findInitContainer(result.Spec.InitContainers, truststoreVolumeName)
			Expect(initContainer).NotTo(BeNil())
			Expect(initContainer.Resources).To(Equal(clusterObject.Spec.Bootstrap.Resources))
		})
	})

	When("validating the custom resource", func() {
		var ns *corev1.Namespace

		BeforeEach(func() {
			ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "trusted-certs-cr-"}}
			Expect(k8sClient.Create(context.Background(), ns)).To(Succeed())
		})

		newCluster := func(certs ...opensearchv1.TrustedCertificate) *opensearchv1.OpenSearchCluster {
			cluster := ClusterDescWithTrustedCertificates(certs...)
			cluster.Namespace = ns.Name
			cluster.Spec.NodePools = []opensearchv1.NodePool{nodePool}
			return &cluster
		}

		It("accepts a Secret or a ConfigMap", func() {
			Expect(k8sClient.Create(context.Background(), newCluster(secretCert, configMapCert))).To(Succeed())
		})

		It("rejects an entry with both a Secret and a ConfigMap", func() {
			err := k8sClient.Create(context.Background(), newCluster(opensearchv1.TrustedCertificate{
				Secret:    secretCert.Secret,
				ConfigMap: configMapCert.ConfigMap,
			}))
			Expect(err).To(MatchError(ContainSubstring("exactly one of secret, configMap must be set")))
		})

		It("rejects an empty entry", func() {
			err := k8sClient.Create(context.Background(), newCluster(opensearchv1.TrustedCertificate{}))
			Expect(err).To(MatchError(ContainSubstring("exactly one of secret, configMap must be set")))
		})

		It("rejects an empty name", func() {
			err := k8sClient.Create(context.Background(), newCluster(opensearchv1.TrustedCertificate{
				Secret: &opensearchv1.TrustedCertificateSource{},
			}))
			Expect(err).To(MatchError(ContainSubstring("trustedCertificates[0].secret.name")))
		})
	})
})
