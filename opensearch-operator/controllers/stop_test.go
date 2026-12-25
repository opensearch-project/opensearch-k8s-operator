package controllers

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/jarcoal/httpmock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Stopping and starting a cluster", Ordered, func() {
	const (
		clusterName = "stop-start"
		namespace   = clusterName
		timeout     = time.Second * 30
		interval    = time.Millisecond * 250
	)
	var (
		ctx        = context.Background()
		cluster    = ComposeOpensearchCrd(clusterName, namespace)
		getCluster = func(g Gomega) opensearchv1.OpenSearchCluster {
			c := opensearchv1.OpenSearchCluster{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&cluster), &c)).To(Succeed())
			return c
		}
		getSts = func(g Gomega) appsv1.StatefulSet {
			sts := appsv1.StatefulSet{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: builders.StsName(&cluster, &cluster.Spec.NodePools[0])}, &sts)).To(Succeed())
			return sts
		}
		dashboardsReplicas = func(g Gomega) int32 {
			deployment := appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterName + "-dashboards"}, &deployment)).To(Succeed())
			return ptr.Deref(deployment.Spec.Replicas, 1)
		}
		getCertificate = func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterName + "-transport-cert"}, &corev1.Secret{})
		}
		expectNoBootstrapPod = func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: builders.BootstrapPodName(&cluster)}, &corev1.Pod{})
			g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "bootstrap pod: %v", err)
		}
		updateSpec = func(mutate func(*opensearchv1.OpenSearchCluster)) {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				c := opensearchv1.OpenSearchCluster{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&cluster), &c); err != nil {
					return err
				}
				mutate(&c)
				return k8sClient.Update(ctx, &c)
			})).To(Succeed())
		}
		expectReady = func() {
			Eventually(func(g Gomega) {
				g.Expect(MarkStsReady(k8sClient, namespace)).To(Succeed())
				c := getCluster(g)
				g.Expect(c.Status.Phase).To(Equal(opensearchv1.PhaseRunning))
				g.Expect(c.Status.Initialized).To(BeTrue())
				ready := apimeta.FindStatusCondition(c.Status.Conditions, opensearchv1.ConditionReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(ready.ObservedGeneration).To(Equal(c.Generation))
				g.Expect(getSts(g).Spec.Replicas).To(HaveValue(Equal(int32(3))))
				g.Expect(getSts(g).Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.DeletePersistentVolumeClaimRetentionPolicyType))
				g.Expect(dashboardsReplicas(g)).To(Equal(int32(2)))
				expectNoBootstrapPod(g)
			}, timeout, interval).Should(Succeed())
		}
	)
	// Three PVC-backed cluster managers and Dashboards. whenScaled: Delete would delete the data on a scale to 0.
	cluster.Spec.General.AdditionalVolumes = nil
	cluster.Spec.General.Monitoring = opensearchv1.MonitoringConfig{}
	cluster.Spec.General.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
		WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
		WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
	}
	cluster.Spec.Security = &opensearchv1.Security{Tls: &opensearchv1.TlsConfig{Transport: &opensearchv1.TlsConfigTransport{Generate: true}}}
	cluster.Spec.Dashboards.Replicas = ptr.To(int32(2))
	cluster.Spec.NodePools = cluster.Spec.NodePools[:1]
	cluster.Spec.NodePools[0].Persistence = nil

	BeforeAll(func() {
		body := fmt.Sprintf(`[{"name":%q}`, builders.BootstrapPodName(&cluster))
		for _, name := range builders.ExpectedMasterNodeNames(&cluster) {
			body += fmt.Sprintf(`,{"name":%q}`, name)
		}
		osTransport.RegisterResponder(http.MethodGet, catNodesRoute, httpmock.NewStringResponder(200, body+"]"))
		osTransport.RegisterResponder(http.MethodGet, "=~^"+regexp.QuoteMeta(helpers.ClusterURL(&cluster))+"/_cluster/health",
			httpmock.NewStringResponder(200, `{"status":"green","number_of_nodes":3}`))

		Expect(CreateNamespace(k8sClient, &cluster)).To(Succeed())
		Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
		expectReady()
	})

	AfterAll(func() {
		registerDefaultCatNodesResponder()
	})

	It("scales everything to 0 and keeps the volumes", func() {
		updateSpec(func(c *opensearchv1.OpenSearchCluster) { c.Spec.Stopped = true })

		Eventually(func(g Gomega) {
			g.Expect(MarkStsReady(k8sClient, namespace)).To(Succeed())
			sts := getSts(g)
			g.Expect(sts.Spec.Replicas).To(HaveValue(Equal(int32(0))))
			g.Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
			g.Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(appsv1.DeletePersistentVolumeClaimRetentionPolicyType))
			g.Expect(dashboardsReplicas(g)).To(Equal(int32(0)))

			c := getCluster(g)
			g.Expect(c.Status.Phase).To(Equal(opensearchv1.PhaseStopped))
			g.Expect(c.Status.Initialized).To(BeTrue())
			ready := apimeta.FindStatusCondition(c.Status.Conditions, opensearchv1.ConditionReady)
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(opensearchv1.ReasonStopped))
			g.Expect(ready.ObservedGeneration).To(Equal(c.Generation))
			g.Expect(apimeta.IsStatusConditionFalse(c.Status.Conditions, opensearchv1.ConditionDegraded)).To(BeTrue())
			g.Expect(apimeta.IsStatusConditionFalse(c.Status.Conditions, opensearchv1.ConditionProgressing)).To(BeTrue())
		}, timeout, interval).Should(Succeed())
	})

	It("stays stopped without a bootstrap pod when the cluster is reconciled again", func() {
		// No write at all: whenScaled: Delete must not even show up for a moment.
		generation := getSts(Default).Generation
		Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: clusterName + "-transport-cert"}})).To(Succeed())
		updateSpec(func(c *opensearchv1.OpenSearchCluster) { c.Annotations = map[string]string{"touched": "true"} })
		Consistently(func(g Gomega) {
			g.Expect(getSts(g).Spec.Replicas).To(HaveValue(Equal(int32(0))))
			g.Expect(getSts(g).Generation).To(Equal(generation))
			g.Expect(dashboardsReplicas(g)).To(Equal(int32(0)))
			g.Expect(k8serrors.IsNotFound(getCertificate())).To(BeTrue(), "another reconciler ran while the cluster was stopped")
			expectNoBootstrapPod(g)
		}, 3*time.Second, interval).Should(Succeed())
	})

	It("starts all replicas in one step without a new bootstrap", func() {
		updateSpec(func(c *opensearchv1.OpenSearchCluster) { c.Spec.Stopped = false })

		Eventually(func(g Gomega) {
			expectNoBootstrapPod(g)
			replicas := *getSts(g).Spec.Replicas
			if replicas != 0 && replicas != 3 {
				StopTrying(fmt.Sprintf("started %d of 3 replicas", replicas)).Now()
			}
			if replicas == 3 && getCertificate() != nil {
				StopTrying("started the nodes before their certificate was renewed").Now()
			}
			g.Expect(replicas).To(Equal(int32(3)))
		}, timeout, 20*time.Millisecond).Should(Succeed())
		expectReady()
	})

	It("can be stopped a second time", func() {
		updateSpec(func(c *opensearchv1.OpenSearchCluster) { c.Spec.Stopped = true })
		Eventually(func(g Gomega) {
			sts := getSts(g)
			g.Expect(sts.Spec.Replicas).To(HaveValue(Equal(int32(0))))
			g.Expect(sts.Annotations).To(HaveKeyWithValue(helpers.StoppedReplicasAnnotation, "3"))
		}, timeout, interval).Should(Succeed())
	})
})
