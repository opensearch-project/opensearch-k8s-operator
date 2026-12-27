package operatortests

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func verifyDataIntegrityAcrossUpgrade(
	dataManager *TestDataManager,
	operations *ClusterOperations,
	clusterName string,
	expectedPreUpgradeHealth string,
) {
	By("Importing test data into OpenSearch indices")
	testData, err := dataManager.ImportTestData(getDefaultTestData())
	Expect(err).NotTo(HaveOccurred())
	GinkgoWriter.Printf("  + Test data imported: %d indices\n", len(testData))

	if expectedPreUpgradeHealth != "" {
		health, err := dataManager.osClient.GetHealth()
		Expect(err).NotTo(HaveOccurred())
		Expect(health.Status).To(Equal(expectedPreUpgradeHealth))
		GinkgoWriter.Printf("  + Cluster health verified before upgrade: %s\n", expectedPreUpgradeHealth)
	}

	By("Verifying data integrity before upgrade")
	Expect(dataManager.ValidateDataIntegrity(testData)).To(Succeed())
	GinkgoWriter.Printf("  + Data integrity verified before upgrade\n")

	By("Upgrading OpenSearch and Dashboards from 2.19.4 to 3.4.0")
	Expect(operations.UpgradeCluster(clusterName, "3.4.0", "3.4.0")).To(Succeed())
	GinkgoWriter.Printf("  + Upgrade request submitted\n")

	By("Waiting for OpenSearch upgrade to complete")
	Expect(operations.WaitForUpgradeComplete(
		clusterName,
		"docker.io/opensearchproject/opensearch:3.4.0",
		time.Minute*30,
	)).To(Succeed())
	GinkgoWriter.Printf("  + OpenSearch upgrade completed successfully\n")

	By("Waiting for Dashboards upgrade to complete")
	Expect(operations.WaitForDashboardsReady(clusterName, time.Minute*8)).To(Succeed())
	GinkgoWriter.Printf("  + Dashboards upgrade completed successfully\n")

	By("Reconnecting to cluster after upgrade")
	Expect(dataManager.Reconnect(false)).To(Succeed())
	GinkgoWriter.Printf("  + Reconnected to cluster\n")

	By("Verifying data integrity after upgrade")
	Expect(dataManager.ValidateDataIntegrity(testData)).To(Succeed())
	GinkgoWriter.Printf("  + Data integrity verified after upgrade\n")

	By("Verifying cluster health (allowing yellow status)")
	Expect(dataManager.ValidateClusterHealth(true)).To(Succeed())
	GinkgoWriter.Printf("  + Cluster health verified\n")
}

var _ = Describe("DataIntegrityUpgrade", func() {
	var (
		clusterName = "test-cluster"
		namespace   = "default"
		dataManager *TestDataManager
		operations  *ClusterOperations
	)

	BeforeEach(func() {
		dataManager, operations = setupDataIntegrityTest(clusterName, namespace)
	})

	It("should maintain data integrity during version upgrade", func() {
		verifyDataIntegrityAcrossUpgrade(dataManager, operations, clusterName, "")
	})
})

var _ = Describe("DataIntegritySingleNodeUpgrade", func() {
	const (
		clusterName = "test-cluster-single-node"
		namespace   = "default"
		manifest    = "test-cluster-single-node"
	)
	var (
		dataManager *TestDataManager
		operations  *ClusterOperations
	)

	BeforeEach(func() {
		By("Creating the single-node cluster")
		Expect(CreateKubernetesObjects(manifest)).To(Succeed())

		operations = NewClusterOperations(k8sClient, namespace)
		Expect(operations.WaitForNodePoolReady(clusterName, "masters", 1, time.Minute*15)).To(Succeed())

		By("Verifying the single-node cluster has no bootstrap pod or PVC")
		err := k8sClient.Get(context.Background(), client.ObjectKey{
			Name:      clusterName + "-bootstrap-0",
			Namespace: namespace,
		}, &corev1.Pod{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Get(context.Background(), client.ObjectKey{
			Name:      clusterName + "-bootstrap-data",
			Namespace: namespace,
		}, &corev1.PersistentVolumeClaim{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		By("Initializing test data manager")
		var errManager error
		dataManager, errManager = NewTestDataManager(k8sClient, clusterName, namespace, false)
		Expect(errManager).NotTo(HaveOccurred())
		GinkgoWriter.Printf("  + Test data manager initialized\n")

		By("Initializing cluster operations helper")
		GinkgoWriter.Printf("  + Cluster operations helper initialized\n")
	})

	AfterEach(func() {
		if !ShouldSkipCleanup() {
			Cleanup(manifest)
			CleanupPVCs(clusterName, namespace)
		}
	})

	It("should maintain data integrity while upgrading a yellow single-node cluster", func() {
		verifyDataIntegrityAcrossUpgrade(dataManager, operations, clusterName, "yellow")
	})
})
