package operatortests

import (
	"context"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	appsv1 "k8s.io/api/apps/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DataIntegrityMasterPoolRemoval", func() {
	var (
		clusterName = "test-cluster"
		namespace   = "default"
		dataManager *TestDataManager
		operations  *ClusterOperations
	)

	BeforeEach(func() {
		dataManager, operations = setupDataIntegrityTest(clusterName, namespace)
	})

	nodePool := func(component string) opensearchv1.NodePool {
		cluster := &opensearchv1.OpenSearchCluster{}
		Expect(operations.k8sClient.Get(context.Background(), client.ObjectKey{Name: clusterName, Namespace: namespace}, cluster)).To(Succeed())
		for _, pool := range cluster.Spec.NodePools {
			if pool.Component == component {
				return pool
			}
		}
		Fail("node pool " + component + " not found")
		return opensearchv1.NodePool{}
	}

	statefulSetGone := func(component string) bool {
		var sts appsv1.StatefulSet
		err := operations.k8sClient.Get(context.Background(), client.ObjectKey{Name: clusterName + "-" + component, Namespace: namespace}, &sts)
		return k8serrors.IsNotFound(err)
	}

	nodesOfPool := func(component string) ([]string, error) {
		nodes, err := dataManager.osClient.CatNodes()
		if err != nil {
			return nil, err
		}
		prefix := clusterName + "-" + component + "-"
		var names []string
		for _, n := range nodes {
			if !strings.HasPrefix(n.Name, prefix) {
				continue
			}
			// Skip names like masters-new-0.
			if _, err := strconv.Atoi(strings.TrimPrefix(n.Name, prefix)); err != nil {
				continue
			}
			names = append(names, n.Name)
		}
		return names, nil
	}

	// removePoolWatchingVoters removes a cluster-manager pool and polls the voting
	// config exclusions until its StatefulSet is gone, returning the most it saw at once.
	removePoolWatchingVoters := func(component string) int {
		Expect(operations.RemoveNodePool(clusterName, component)).To(Succeed())
		mostExcluded := 0
		Eventually(func(g Gomega) {
			excluded, err := dataManager.osClient.GetVotingConfigExclusions(context.Background())
			g.Expect(err).NotTo(HaveOccurred())
			mostExcluded = max(mostExcluded, len(excluded))
			g.Expect(statefulSetGone(component)).To(BeTrue())
		}, time.Minute*20, time.Second*2).Should(Succeed())
		return mostExcluded
	}

	It("should remove a cluster-manager pool one voter at a time", func() {
		original := nodePool("masters")
		replacement := original
		replacement.Component = "masters-new"
		Expect(replacement.Replicas).To(Equal(int32(3)))

		// The cluster is shared with the other specs: bring the original pool back
		// and drop the replacement even when a step below fails.
		DeferCleanup(func() {
			if statefulSetGone("masters") {
				Eventually(func() error {
					return operations.AddNodePool(clusterName, original)
				}, time.Minute, time.Second*5).Should(Succeed())
			}
			Expect(operations.WaitForNodePoolReady(clusterName, "masters", 3, time.Minute*10)).To(Succeed())
			if !statefulSetGone("masters-new") {
				Expect(removePoolWatchingVoters("masters-new")).To(BeNumerically("<=", 1))
			}
		})

		By("Importing test data")
		testData, err := dataManager.ImportTestData(getDefaultTestData())
		Expect(err).NotTo(HaveOccurred())

		By("Adding a second cluster-manager pool of 3")
		Expect(operations.AddNodePool(clusterName, replacement)).To(Succeed())
		Expect(operations.WaitForNodePoolReady(clusterName, "masters-new", 3, time.Minute*10)).To(Succeed())
		Eventually(func() ([]string, error) {
			return nodesOfPool("masters-new")
		}, time.Minute*5, time.Second*5).Should(HaveLen(3))

		By("Removing the original cluster-manager pool")
		Expect(removePoolWatchingVoters("masters")).To(BeNumerically("<=", 1),
			"more than one voter was excluded at the same time")

		By("Verifying the old cluster managers left and no exclusion is left behind")
		Expect(dataManager.Reconnect(false)).To(Succeed())
		Eventually(func() ([]string, error) {
			return nodesOfPool("masters")
		}, time.Minute*5, time.Second*5).Should(BeEmpty())
		Eventually(func() ([]string, error) {
			return dataManager.osClient.GetVotingConfigExclusions(context.Background())
		}, time.Minute*5, time.Second*5).Should(BeEmpty())

		By("Verifying cluster health and data")
		Eventually(func() error {
			return dataManager.ValidateClusterHealth(false)
		}, time.Minute*5, time.Second*5).Should(Succeed())
		Expect(dataManager.ValidateDataIntegrity(testData)).To(Succeed())
	})
})
