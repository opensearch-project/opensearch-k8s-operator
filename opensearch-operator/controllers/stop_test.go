package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/samber/lo"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Stopping and starting a cluster", Ordered, func() {
	const (
		clusterName = "stop-start"
		namespace   = clusterName
		timeout     = time.Second * 30
		interval    = time.Second * 1
	)
	var (
		cluster       = ComposeOpensearchCrd(clusterName, namespace)
		bootstrapName = builders.BootstrapPodName(&cluster)
		getCluster    = func() opensearchv1.OpenSearchCluster {
			c := opensearchv1.OpenSearchCluster{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(&cluster), &c)).To(Succeed())
			return c
		}
		getSts = func() appsv1.StatefulSet {
			sts := appsv1.StatefulSet{}
			Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: builders.StsName(&cluster, &cluster.Spec.NodePools[0]), Namespace: namespace}, &sts)).To(Succeed())
			return sts
		}
		dashboardsReplicas = func() int32 {
			deployment := appsv1.Deployment{}
			Expect(k8sClient.Get(context.Background(), types.NamespacedName{Name: clusterName + "-dashboards", Namespace: namespace}, &deployment)).To(Succeed())
			return ptr.Deref(deployment.Spec.Replicas, 1)
		}
		setStopped = func(stopped bool) {
			patch := []byte(`{"spec":{"stopped":false}}`)
			if stopped {
				patch = []byte(`{"spec":{"stopped":true}}`)
			}
			Expect(k8sClient.Patch(context.Background(), &cluster, client.RawPatch(types.MergePatchType, patch))).To(Succeed())
		}
		bootstrapPodExists = func() bool {
			return IsCreated(context.Background(), k8sClient, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: bootstrapName, Namespace: namespace}})
		}
		setReplicas = func(replicas int) {
			patch := fmt.Sprintf(`[{"op":"replace","path":"/spec/nodePools/0/replicas","value":%d}]`, replicas)
			Expect(k8sClient.Patch(context.Background(), &cluster, client.RawPatch(types.JSONPatchType, []byte(patch)))).To(Succeed())
		}
		template corev1.PodTemplateSpec
	)
	cluster.Spec.General.AdditionalVolumes = nil
	cluster.Spec.General.Monitoring = opensearchv1.MonitoringConfig{}
	// With the security plugin on, the securityconfig reconciler adds a mount to the node pods.
	cluster.Spec.Security = &opensearchv1.Security{Tls: &opensearchv1.TlsConfig{
		Transport: &opensearchv1.TlsConfigTransport{Generate: true},
		Http:      &opensearchv1.TlsConfigHttp{Generate: true},
	}}
	cluster.Spec.General.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
		WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
		WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
	}
	// Three managers on PVCs; the composed CR defaults to emptyDir, which can't be stopped.
	cluster.Spec.NodePools = cluster.Spec.NodePools[:1]
	cluster.Spec.NodePools[0].Persistence = nil
	masterPool := cluster.Spec.NodePools[0]

	BeforeAll(func() {
		Expect(CreateNamespace(k8sClient, &cluster)).Should(Succeed())
		Expect(k8sClient.Create(context.Background(), &cluster)).Should(Succeed())
		Eventually(bootstrapPodExists, timeout, interval).Should(BeTrue())

		// Bootstrap the cluster: every manager has joined, so the bootstrap pod goes away.
		nodes := []string{bootstrapName}
		nodes = append(nodes, builders.ExpectedMasterNodeNames(&cluster)...)
		body, err := json.Marshal(lo.Map(nodes, func(name string, _ int) map[string]string { return map[string]string{"name": name} }))
		Expect(err).NotTo(HaveOccurred())
		osTransport.RegisterResponder(http.MethodGet, catNodesRoute, httpmock.NewBytesResponder(200, body))
		Eventually(func() bool {
			_ = MarkStsReady(k8sClient, namespace)
			// envtest runs no Job controller: complete the securityconfig update job ourselves.
			job := batchv1.Job{}
			if k8sClient.Get(context.Background(), types.NamespacedName{Name: clusterName + "-securityconfig-update", Namespace: namespace}, &job) == nil && job.Status.Succeeded == 0 {
				job.Status.Succeeded = 1
				_ = k8sClient.Status().Update(context.Background(), &job)
			}
			return getCluster().Status.Initialized && !bootstrapPodExists()
		}, timeout, interval).Should(BeTrue())
		Expect(dashboardsReplicas()).To(Equal(int32(3)))
	})

	AfterAll(func() {
		registerDefaultCatNodesResponder()
	})

	It("should scale the node pool and Dashboards to zero and keep the PVCs", func() {
		template = getSts().Spec.Template
		setStopped(true)
		Eventually(func() int32 { return ptr.Deref(getSts().Spec.Replicas, 1) }, timeout, interval).Should(Equal(int32(0)))
		Expect(getSts().Spec.PersistentVolumeClaimRetentionPolicy).To(Equal(&appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
			WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
		}))
		Eventually(dashboardsReplicas, timeout, interval).Should(Equal(int32(0)))
		// A changed template would roll every node once the cluster has started.
		Consistently(func() corev1.PodTemplateSpec { return getSts().Spec.Template }, 3*time.Second, interval).Should(Equal(template))
	})

	It("should report the cluster as stopped once the pods are gone", func() {
		Eventually(func(g Gomega) {
			// Removes the pods past the StatefulSet's replicas, as the StatefulSet controller would.
			g.Expect(MarkStsReady(k8sClient, namespace)).To(Succeed())
			c := getCluster()
			ready := apimeta.FindStatusCondition(c.Status.Conditions, opensearchv1.ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(opensearchv1.ReasonStopped))
			g.Expect(ready.Message).To(Equal("cluster is stopped"))
			g.Expect(apimeta.IsStatusConditionFalse(c.Status.Conditions, opensearchv1.ConditionDegraded)).To(BeTrue())
			g.Expect(apimeta.IsStatusConditionFalse(c.Status.Conditions, opensearchv1.ConditionProgressing)).To(BeTrue())
		}, timeout, interval).Should(Succeed())
		Expect(getCluster().Status.Initialized).To(BeTrue())
		Consistently(bootstrapPodExists, 3*time.Second, interval).Should(BeFalse())
	})

	It("should leave the volumes alone while stopped", func() {
		// The resize patches the PVCs of the StatefulSet's current replicas, none while stopped,
		// and recreating the StatefulSet with the new size would skip them for good.
		patch := []byte(`[{"op":"replace","path":"/spec/nodePools/0/diskSize","value":"40Gi"}]`)
		Expect(k8sClient.Patch(context.Background(), &cluster, client.RawPatch(types.JSONPatchType, patch))).To(Succeed())
		Consistently(func(g Gomega) {
			sts := getSts()
			g.Expect(sts.DeletionTimestamp).To(BeNil())
			g.Expect(sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String()).To(Equal("32Gi"))
		}, 3*time.Second, interval).Should(Succeed())
		// Set it back: envtest has no PVCs for the resize after the start.
		patch = []byte(`[{"op":"replace","path":"/spec/nodePools/0/diskSize","value":"32Gi"}]`)
		Expect(k8sClient.Patch(context.Background(), &cluster, client.RawPatch(types.JSONPatchType, patch))).To(Succeed())
	})

	It("should not start while a node pool has fewer replicas than when it was stopped", func() {
		// envtest runs no webhook, which would reject this.
		setReplicas(2)
		setStopped(false)
		Eventually(func(g Gomega) {
			ready := apimeta.FindStatusCondition(getCluster().Status.Conditions, opensearchv1.ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Reason).To(Equal(opensearchv1.ReasonReconcileError))
			g.Expect(ready.Message).To(ContainSubstring("the replicas of node pool master were lowered from 3 to 2"))
		}, timeout, interval).Should(Succeed())
		Consistently(func() int32 { return ptr.Deref(getSts().Spec.Replicas, 1) }, 3*time.Second, interval).Should(Equal(int32(0)))
		Expect(dashboardsReplicas()).To(Equal(int32(0)))
	})

	It("should start with the spec's replicas in one step and the configured retention policy", func() {
		setReplicas(int(masterPool.Replicas))
		Eventually(func() int32 { return ptr.Deref(getSts().Spec.Replicas, 1) }, timeout, interval).Should(Equal(masterPool.Replicas))
		Expect(getSts().Spec.PersistentVolumeClaimRetentionPolicy).To(Equal(cluster.Spec.General.PersistentVolumeClaimRetentionPolicy))
		Eventually(func() bool { return helpers.IsStopInEffect(ptr.To(getCluster())) }, timeout, interval).Should(BeFalse())
		Eventually(dashboardsReplicas, timeout, interval).Should(Equal(int32(3)))
		Expect(getCluster().Status.Initialized).To(BeTrue())
		Expect(bootstrapPodExists()).To(BeFalse())
		Expect(getSts().Spec.Template).To(Equal(template))
	})
})
