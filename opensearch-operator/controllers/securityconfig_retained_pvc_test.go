package controllers

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A cluster re-created over retained data PVCs is initialized from the start, but none of its
// nodes is ready until the securityconfig job has applied the new admin password, so the job
// must not wait on the cluster Service (#1716).
var _ = Describe("Securityconfig job over retained PVCs", Ordered, func() {
	const (
		clusterName = "securityconfig-retained-pvc"
		namespace   = clusterName
		timeout     = time.Second * 30
		interval    = time.Second * 1
	)
	cluster := opensearchv1.OpenSearchCluster{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace},
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{
				ServiceName: "logs",
				Version:     "2.19.0",
			},
			Security: &opensearchv1.Security{Tls: &opensearchv1.TlsConfig{
				Transport: &opensearchv1.TlsConfigTransport{Generate: true},
				Http:      &opensearchv1.TlsConfigHttp{Generate: true},
			}},
			NodePools: []opensearchv1.NodePool{{
				Component: "masters",
				Replicas:  3,
				DiskSize:  resource.MustParse("1Gi"),
				Roles:     []string{"cluster_manager", "data"},
			}},
		},
	}
	masterPool := cluster.Spec.NodePools[0]

	BeforeAll(func() {
		Expect(CreateNamespace(k8sClient, &cluster)).Should(Succeed())
		retained := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "data-" + builders.StsName(&cluster, &masterPool) + "-0",
				Namespace: namespace,
				Labels:    map[string]string{helpers.ClusterLabel: clusterName, helpers.NodePoolLabel: masterPool.Component},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		Expect(k8sClient.Create(context.Background(), retained)).To(Succeed())
		Expect(k8sClient.Create(context.Background(), &cluster)).Should(Succeed())
	})

	It("should run the job against the discovery Service", func() {
		job := batchv1.Job{}
		Eventually(func() error {
			return k8sClient.Get(context.Background(), client.ObjectKey{Name: clusterName + "-securityconfig-update", Namespace: namespace}, &job)
		}, timeout, interval).Should(Succeed())

		c := opensearchv1.OpenSearchCluster{}
		Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(&cluster), &c)).To(Succeed())
		Expect(c.Status.Initialized).To(BeTrue())
		Expect(c.Status.AvailableNodes).To(BeZero())

		Expect(job.Spec.Template.Spec.Containers[0].Args).To(HaveLen(1))
		args := job.Spec.Template.Spec.Containers[0].Args[0]
		Expect(args).To(ContainSubstring("-h " + clusterName + "-discovery." + namespace + ".svc.cluster.local -p 9200"))
		Expect(args).ToNot(ContainSubstring("-h logs."))
		// The command built from the generated securityconfig secret, not the apply-all one.
		Expect(args).To(ContainSubstring("-t internalusers"))
		Expect(args).ToNot(ContainSubstring(" -cd "))
	})
})
