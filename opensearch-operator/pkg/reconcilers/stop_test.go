package reconcilers

import (
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/mocks/github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"github.com/stretchr/testify/mock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Stop reconciler", func() {
	var (
		mockClient *k8s.MockK8sClient
		cluster    *opensearchv1.OpenSearchCluster
		underTest  func() *StopReconciler
		stsWith    = func(replicas int32) appsv1.StatefulSet {
			return appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(replicas)}}
		}
		masterSts = func() appsv1.StatefulSet {
			return appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-masters", Labels: map[string]string{helpers.NodePoolLabel: "masters"}}}
		}
		listStatefulSets = func(items ...appsv1.StatefulSet) {
			mockClient.EXPECT().ListStatefulSets(client.InNamespace("default"), client.MatchingLabels{helpers.ClusterLabel: "test-cluster"}).
				Return(appsv1.StatefulSetList{Items: items}, nil)
		}
		podWithData = func(name string, source corev1.VolumeSource) corev1.Pod {
			return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: source}}}}
		}
		// The keystore emptyDir isn't the data volume, so it doesn't hold the stop.
		onPVC = func(name string) corev1.Pod {
			pod := podWithData(name, corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-" + name}})
			keystore := corev1.Volume{Name: "keystore", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
			pod.Spec.Volumes = append([]corev1.Volume{keystore}, pod.Spec.Volumes...)
			return pod
		}
		onHostPath = func(name, path string) corev1.Pod {
			return podWithData(name, corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path}})
		}
		hostPathPool = func(c *opensearchv1.OpenSearchCluster) {
			c.Spec.NodePools[0].Persistence = &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/opensearch"}}}
		}
		listPods = func(pods ...corev1.Pod) {
			mockClient.EXPECT().ListPods(mock.Anything).Return(corev1.PodList{Items: pods}, nil)
		}
		// No pod left on emptyDir, no removed node pools and no bootstrap pod.
		nothingLeftOver = func() {
			listPods(onPVC("test-cluster-masters-0"))
			listStatefulSets(masterSts())
			mockClient.EXPECT().GetPod("test-cluster-bootstrap-0", "default").Return(corev1.Pod{}, NotFoundError())
		}
		// expectStatusWrite allows one status write and returns the componentsStatus it writes,
		// applied to a copy of the cluster.
		expectStatusWrite = func() *[]opensearchv1.ComponentStatus {
			written := &[]opensearchv1.ComponentStatus{}
			mockClient.EXPECT().UpdateOpenSearchClusterStatus(mock.Anything, mock.Anything).
				RunAndReturn(func(_ types.NamespacedName, mutate func(*opensearchv1.OpenSearchCluster)) error {
					c := cluster.DeepCopy()
					mutate(c)
					*written = c.Status.ComponentsStatus
					return nil
				}).Once()
			return written
		}
		stopEntry = func(status, description string) opensearchv1.ComponentStatus {
			return opensearchv1.ComponentStatus{Component: helpers.StopComponent, Status: status, Description: description}
		}
		stoppedEntry = opensearchv1.ComponentStatus{Component: helpers.StopComponent, Status: helpers.StopStatusStopped, Conditions: []string{"masters=3", "persistence:masters=pvc"}}
	)

	BeforeEach(func() {
		mockClient = k8s.NewMockK8sClient(GinkgoT())
		cluster = &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
			Spec: opensearchv1.ClusterSpec{
				Stopped:   true,
				General:   opensearchv1.GeneralConfig{Version: "2.11.0"},
				NodePools: []opensearchv1.NodePool{{Component: "masters", Roles: []string{"cluster_manager", "data"}, Replicas: 3}},
			},
			Status: opensearchv1.ClusterStatus{Initialized: true, Version: "2.11.0"},
		}
		underTest = func() *StopReconciler {
			return &StopReconciler{client: mockClient, recorder: record.NewFakeRecorder(10), instance: cluster, logger: logr.Discard()}
		}
	})

	It("records the stop and ends the pass when nothing is in flight", func() {
		cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{stopEntry(helpers.StopStatusWaiting, "rolling restart in progress")}
		mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(stsWith(3), nil)
		nothingLeftOver()
		written := expectStatusWrite()
		result, err := underTest().Reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(*written).To(Equal([]opensearchv1.ComponentStatus{stoppedEntry}))
		// The requeue keeps the scaler, upgrade and restart reconcilers from running in this pass.
		Expect(result.Requeue).To(BeTrue())

		cluster.Status.ComponentsStatus = *written
		result, err = underTest().Reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Requeue).To(BeFalse(), "an already stopped cluster has nothing left to decide")
	})

	It("decides again when the spec changed since the pass read it", func() {
		// The webhook allows any change until the stop has taken effect, so the recorded replicas
		// and data volumes must come from the spec that is current when they are written.
		cluster.Generation = 4
		cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{stopEntry(helpers.StopStatusWaiting, "rolling restart in progress")}
		mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(stsWith(3), nil)
		nothingLeftOver()
		var written []opensearchv1.ComponentStatus
		mockClient.EXPECT().UpdateOpenSearchClusterStatus(mock.Anything, mock.Anything).
			RunAndReturn(func(_ types.NamespacedName, mutate func(*opensearchv1.OpenSearchCluster)) error {
				current := cluster.DeepCopy()
				current.Generation = 5
				mutate(current)
				written = current.Status.ComponentsStatus
				return nil
			}).Once()
		recorder := record.NewFakeRecorder(10)
		r := underTest()
		r.recorder = recorder
		result, err := r.Reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Requeue).To(BeTrue())
		Expect(written).To(Equal(cluster.Status.ComponentsStatus), "the stop isn't recorded")
		Expect(recorder.Events).NotTo(Receive())
	})

	It("drops a waiting stop when spec.stopped is cleared", func() {
		cluster.Spec.Stopped = false
		cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Scaler", Status: "Running", Description: "masters"}, stopEntry(helpers.StopStatusWaiting, "scaling: masters: Running")}
		written := expectStatusWrite()
		result, err := underTest().Reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Requeue).To(BeFalse())
		Expect(*written).To(Equal([]opensearchv1.ComponentStatus{{Component: "Scaler", Status: "Running", Description: "masters"}}))
	})

	It("refuses to stop a cluster with an emptyDir node pool", func() {
		cluster.Spec.NodePools[0].Persistence = &opensearchv1.PersistenceConfig{PersistenceSource: opensearchv1.PersistenceSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
		_, err := underTest().Reconcile()
		Expect(err).To(HaveOccurred())
		Expect(IsTerminal(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("node pool 'masters' uses emptyDir"))
	})

	DescribeTable("waits for work in flight before stopping, and records what it waits for once",
		func(mutate func(*opensearchv1.OpenSearchCluster), sts *appsv1.StatefulSet, expect func(), blocker string) {
			mutate(cluster)
			if sts != nil {
				mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(*sts, nil)
			}
			if expect != nil {
				expect()
			}
			recorder := record.NewFakeRecorder(10)
			reconcile := func() {
				r := underTest()
				r.recorder = recorder
				result, err := r.Reconcile()
				Expect(err).NotTo(HaveOccurred())
				// No requeue, so the rest of the chain runs and the work can finish.
				Expect(result.Requeue).To(BeFalse())
			}

			written := expectStatusWrite()
			reconcile()
			Expect(*written).To(ContainElement(stopEntry(helpers.StopStatusWaiting, blocker)))
			Expect(recorder.Events).To(Receive(HavePrefix("Normal Stop Waiting before stopping the cluster: " + blocker + " ")))

			// The next pass waits for the same thing: no status write (the mock would fail the test) and no event.
			cluster.Status.ComponentsStatus = *written
			reconcile()
			Expect(recorder.Events).NotTo(Receive())
		},
		Entry("the cluster has not bootstrapped", func(c *opensearchv1.OpenSearchCluster) { c.Status.Initialized = false }, nil, nil,
			"the cluster has not bootstrapped yet"),
		Entry("an upgrade has started", func(c *opensearchv1.OpenSearchCluster) {
			c.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: componentNameUpgrader, Description: upgradeTargetDescription, Status: "2.11.0"}}
		}, nil, nil, "upgrading to 2.11.0"),
		Entry("an upgrade is pending", func(c *opensearchv1.OpenSearchCluster) { c.Status.Version = "2.10.0" }, nil, nil, "upgrading to 2.11.0"),
		Entry("a securityconfig job", func(c *opensearchv1.OpenSearchCluster) {
			c.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: securityConfigComponentName, Status: securityConfigStatusRunning}}
		}, nil, nil, "applying the securityconfig"),
		Entry("a scale-down drain", func(c *opensearchv1.OpenSearchCluster) {
			c.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Scaler", Status: "Excluded", Description: "masters"}}
		}, nil, nil, "scaling: masters: Excluded"),
		Entry("a replica change the scaler hasn't picked up", func(*opensearchv1.OpenSearchCluster) {}, ptr.To(stsWith(4)), nil,
			"scaling: node pool masters: 4 of 3 replicas"),
		Entry("a StatefulSet that is being recreated", func(*opensearchv1.OpenSearchCluster) {}, nil, func() {
			mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(appsv1.StatefulSet{}, NotFoundError())
		}, "waiting for StatefulSet test-cluster-masters"),
		Entry("a pod that is still on emptyDir after a move to a PVC", func(*opensearchv1.OpenSearchCluster) {}, ptr.To(stsWith(3)), func() {
			listPods(onPVC("test-cluster-masters-0"), podWithData("test-cluster-masters-1", corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}))
		}, "moving node pool masters to its new data volume"),
		Entry("a pod that is still on hostPath after a move to a PVC", func(*opensearchv1.OpenSearchCluster) {}, ptr.To(stsWith(3)), func() {
			listPods(onPVC("test-cluster-masters-0"), onHostPath("test-cluster-masters-1", "/var/opensearch"))
		}, "moving node pool masters to its new data volume"),
		Entry("a pod that is still on a PVC after a move to hostPath", hostPathPool, ptr.To(stsWith(3)), func() {
			listPods(onHostPath("test-cluster-masters-0", "/var/opensearch"), onPVC("test-cluster-masters-1"))
		}, "moving node pool masters to its new data volume"),
		Entry("a pod that is still on emptyDir after a move to hostPath", hostPathPool, ptr.To(stsWith(3)), func() {
			listPods(onHostPath("test-cluster-masters-0", "/var/opensearch"), podWithData("test-cluster-masters-1", corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}))
		}, "moving node pool masters to its new data volume"),
		Entry("a pod that is still on the old hostPath", hostPathPool, ptr.To(stsWith(3)), func() {
			listPods(onHostPath("test-cluster-masters-0", "/var/opensearch"), onHostPath("test-cluster-masters-1", "/data"))
		}, "moving node pool masters to its new data volume"),
		Entry("a removed node pool", func(*opensearchv1.OpenSearchCluster) {}, ptr.To(stsWith(3)), func() {
			listPods()
			removed := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-data", Labels: map[string]string{helpers.NodePoolLabel: "data"}}}
			listStatefulSets(masterSts(), removed)
		}, "removing StatefulSet test-cluster-data of a removed node pool"),
		Entry("the bootstrap pod", func(*opensearchv1.OpenSearchCluster) {}, ptr.To(stsWith(3)), func() {
			listPods()
			listStatefulSets(masterSts())
			mockClient.EXPECT().GetPod("test-cluster-bootstrap-0", "default").Return(corev1.Pod{}, nil)
		}, "removing the bootstrap pod"),
	)

	It("stops a hostPath node pool whose pods are on its path", func() {
		hostPathPool(cluster)
		mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(stsWith(3), nil)
		listPods(onHostPath("test-cluster-masters-0", "/var/opensearch"))
		listStatefulSets(masterSts())
		mockClient.EXPECT().GetPod("test-cluster-bootstrap-0", "default").Return(corev1.Pod{}, NotFoundError())
		written := expectStatusWrite()
		_, err := underTest().Reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(*written).To(ContainElement(opensearchv1.ComponentStatus{Component: helpers.StopComponent, Status: helpers.StopStatusStopped,
			Conditions: []string{"masters=3", "persistence:masters=hostPath:/var/opensearch"}}))
	})

	DescribeTable("doesn't wait for work that leaves nothing behind after a full restart",
		func(inFlight opensearchv1.ComponentStatus) {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{inFlight}
			mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(stsWith(3), nil)
			nothingLeftOver()
			written := expectStatusWrite()
			_, err := underTest().Reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(*written).To(ContainElement(stoppedEntry))
		},
		Entry("a scale-up waiting for a pod that doesn't get ready", opensearchv1.ComponentStatus{Component: "Scaler", Status: "Waiting", Description: "masters"}),
		Entry("a failed securityconfig job, which is retried after the start", opensearchv1.ComponentStatus{Component: securityConfigComponentName, Status: securityConfigStatusFailed}),
		Entry("a rolling restart, whose allocation settings are transient", opensearchv1.ComponentStatus{Component: componentName, Status: statusInProgress}),
	)

	DescribeTable("keeps the cluster stopped when the spec changed in a way the start can't apply",
		func(mutate func(*opensearchv1.OpenSearchCluster), message string) {
			cluster.Spec.Stopped = false
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{stoppedEntry}
			mutate(cluster)
			// No StatefulSet reads and no status write: the mock fails the test on either.
			_, err := underTest().Reconcile()
			Expect(err).To(HaveOccurred())
			Expect(IsTerminal(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("lowered replicas", func(c *opensearchv1.OpenSearchCluster) { c.Spec.NodePools[0].Replicas = 1 },
			"the replicas of node pool masters were lowered from 3 to 1"),
		Entry("a removed node pool", func(c *opensearchv1.OpenSearchCluster) {
			c.Spec.NodePools[0].Component = "managers"
		}, "node pool masters was removed"),
		Entry("a new version", func(c *opensearchv1.OpenSearchCluster) { c.Spec.General.Version = "2.12.0" },
			"general.version was changed from 2.11.0 to 2.12.0"),
		Entry("a new data volume", hostPathPool, "the persistence of node pool masters was changed"),
	)

	It("clears the stop once every node pool is back at its spec replicas", func() {
		cluster.Spec.Stopped = false
		// More replicas than when it was stopped are fine.
		cluster.Spec.NodePools[0].Replicas = 4
		cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{stoppedEntry}

		for _, sts := range []appsv1.StatefulSet{{}, stsWith(0)} {
			if sts.Spec.Replicas == nil {
				mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(sts, NotFoundError()).Once()
			} else {
				mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(sts, nil).Once()
			}
			result, err := underTest().Reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		}

		mockClient.EXPECT().GetStatefulSet("test-cluster-masters", "default").Return(stsWith(4), nil).Once()
		written := expectStatusWrite()
		_, err := underTest().Reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(*written).To(BeEmpty())
	})
})
