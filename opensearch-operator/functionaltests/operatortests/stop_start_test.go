package operatortests

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DataIntegrityStopStart", func() {
	var (
		clusterName = "test-cluster"
		namespace   = "default"
		dataManager *TestDataManager
		operations  *ClusterOperations
	)

	BeforeEach(func() {
		dataManager, operations = setupDataIntegrityTest(clusterName, namespace)
	})

	pvcUIDs := func() map[string]types.UID {
		pvcs := corev1.PersistentVolumeClaimList{}
		Expect(k8sClient.List(context.Background(), &pvcs, client.InNamespace(namespace))).To(Succeed())
		uids := map[string]types.UID{}
		for _, pvc := range pvcs.Items {
			if strings.HasPrefix(pvc.Name, "data-"+clusterName+"-") {
				uids[pvc.Name] = pvc.UID
			}
		}
		return uids
	}
	replicas := func(name string, obj client.Object) int32 {
		Expect(k8sClient.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, obj)).To(Succeed())
		switch o := obj.(type) {
		case *appsv1.StatefulSet:
			return ptr.Deref(o.Spec.Replicas, 1)
		case *appsv1.Deployment:
			return ptr.Deref(o.Spec.Replicas, 1)
		}
		return -1
	}
	nodePods := func() int {
		pods := corev1.PodList{}
		Expect(k8sClient.List(context.Background(), &pods, client.InNamespace(namespace), client.HasLabels{helpers.NodePoolLabel}, client.MatchingLabels{helpers.ClusterLabel: clusterName})).To(Succeed())
		return len(pods.Items)
	}
	bootstrapPodExists := func() bool {
		err := k8sClient.Get(context.Background(), client.ObjectKey{Name: clusterName + "-bootstrap-0", Namespace: namespace}, &corev1.Pod{})
		return !k8serrors.IsNotFound(err)
	}

	It("should keep the data and the PVCs through a stop and a start", func() {
		// The cluster is shared with the other specs: start it again even when a step below fails.
		DeferCleanup(func() {
			Expect(operations.SetStopped(clusterName, false)).To(Succeed())
			Expect(operations.WaitForNodePoolReady(clusterName, "masters", 3, time.Minute*10)).To(Succeed())
			Expect(operations.WaitForNodePoolReady(clusterName, "data", 3, time.Minute*10)).To(Succeed())
		})

		By("Importing test data into OpenSearch indices")
		testData, err := dataManager.ImportTestData(getDefaultTestData())
		Expect(err).NotTo(HaveOccurred())
		Expect(dataManager.ValidateDataIntegrity(testData)).To(Succeed())
		pvcs := pvcUIDs()
		Expect(pvcs).To(HaveLen(6))

		By("Stopping the cluster")
		Expect(operations.SetStopped(clusterName, true)).To(Succeed())
		Eventually(func() int32 { return replicas(clusterName+"-masters", &appsv1.StatefulSet{}) }, time.Minute*5, time.Second*5).Should(BeZero())
		Expect(replicas(clusterName+"-data", &appsv1.StatefulSet{})).To(BeZero())
		Eventually(func() int32 { return replicas(clusterName+"-dashboards", &appsv1.Deployment{}) }, time.Minute*2, time.Second*5).Should(BeZero())
		Eventually(nodePods, time.Minute*5, time.Second*5).Should(BeZero())

		By("Verifying the cluster reports Stopped and kept its PVCs")
		Eventually(func() string {
			cluster := opensearchv1.OpenSearchCluster{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKey{Name: clusterName, Namespace: namespace}, &cluster)).To(Succeed())
			if ready := apimeta.FindStatusCondition(cluster.Status.Conditions, opensearchv1.ConditionReady); ready != nil {
				return ready.Reason
			}
			return ""
		}, time.Minute*2, time.Second*5).Should(Equal(opensearchv1.ReasonStopped))
		Expect(pvcUIDs()).To(Equal(pvcs))

		By("Starting the cluster")
		Expect(operations.SetStopped(clusterName, false)).To(Succeed())
		Eventually(func() int32 { return replicas(clusterName+"-masters", &appsv1.StatefulSet{}) }, time.Minute*2, time.Second).Should(Equal(int32(3)))
		Expect(replicas(clusterName+"-data", &appsv1.StatefulSet{})).To(Equal(int32(3)))
		Expect(operations.WaitForNodePoolReady(clusterName, "masters", 3, time.Minute*10)).To(Succeed())
		Expect(operations.WaitForNodePoolReady(clusterName, "data", 3, time.Minute*10)).To(Succeed())
		Expect(bootstrapPodExists()).To(BeFalse())

		By("Verifying cluster health and data integrity after the start")
		Expect(dataManager.Reconnect(false)).To(Succeed())
		Eventually(func() error {
			return dataManager.ValidateClusterHealth(false)
		}, time.Minute*5, time.Second*5).Should(Succeed())
		Expect(dataManager.ValidateDataIntegrity(testData)).To(Succeed())
		Expect(pvcUIDs()).To(Equal(pvcs))
	})
})
