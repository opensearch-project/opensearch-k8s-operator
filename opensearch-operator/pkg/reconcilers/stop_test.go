package reconcilers

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/builders"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("stop reconciler", func() {
	var (
		cluster *opensearchv1.OpenSearchCluster
		masters *appsv1.StatefulSet
		data    *appsv1.StatefulSet
		events  *record.FakeRecorder
		c       client.Client
	)

	image := func(version string) string { return "docker.io/opensearchproject/opensearch:" + version }
	newSts := func(pool string, replicas int32, stoppedReplicas string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-" + pool,
				Namespace:   "test",
				Labels:      map[string]string{helpers.ClusterLabel: "test", helpers.NodePoolLabel: pool},
				Annotations: map[string]string{helpers.StoppedReplicasAnnotation: stoppedReplicas},
			},
			Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(replicas), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "opensearch", Image: image("2.19.3")}},
			}}},
			Status: appsv1.StatefulSetStatus{Replicas: replicas, ReadyReplicas: replicas, UpdatedReplicas: replicas},
		}
	}
	emptyDirVolume := []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	hostPathVolume := []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/data"}}}}
	pvcVolume := []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-test-data-1"}}}}
	dataPod := func(volumes []corev1.Volume) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-data-1", Namespace: "test"}, Spec: corev1.PodSpec{Volumes: volumes}}
	}
	// beingDeleted works because the fake client only keeps such objects if they have a finalizer.
	beingDeleted := func(obj client.Object, gracePeriod time.Duration) client.Object {
		obj.SetDeletionTimestamp(ptr.To(metav1.NewTime(time.Now().Add(gracePeriod))))
		obj.SetFinalizers([]string{"orphan"})
		return obj
	}
	// reconcile runs both steps like the chain does. It returns the reconciler, the replicas of the
	// masters and data StatefulSets afterwards and the error.
	reconcile := func(extra ...client.Object) (*StopReconciler, []int32, error) {
		c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(append(extra, masters, data)...).Build()
		underTest := NewStopReconciler(c, context.Background(), events, cluster)
		wasStopped := masters.Annotations[helpers.StoppedReplicasAnnotation] != ""
		result, err := underTest.Stop()
		if err == nil && !result.Requeue {
			result, err = underTest.Start()
		}
		// A requeue ends the chain. That must happen while there are no pods and right after the start,
		// and must not happen while the other reconcilers have work to finish.
		Expect(result.Requeue).To(Equal(underTest.StoppedMessage != "" || wasStopped))
		replicas := []int32{}
		for _, name := range []string{masters.Name, data.Name} {
			sts := &appsv1.StatefulSet{}
			Expect(c.Get(context.Background(), client.ObjectKey{Namespace: "test", Name: name}, sts)).To(Succeed())
			replicas = append(replicas, *sts.Spec.Replicas)
		}
		return underTest, replicas, err
	}

	BeforeEach(func() {
		cluster = &opensearchv1.OpenSearchCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test", UID: "cluster-uid"},
			Spec: opensearchv1.ClusterSpec{
				Stopped: true,
				NodePools: []opensearchv1.NodePool{
					{Component: "masters", Replicas: 3, Roles: []string{"cluster_manager"}},
					{Component: "data", Replicas: 2, Roles: []string{"data"}},
				},
			},
			Status: opensearchv1.ClusterStatus{Initialized: true, Version: "2.19.3"},
		}
		cluster.Spec.General.Version = "2.19.3"
		cluster.Spec.Security = &opensearchv1.Security{Tls: &opensearchv1.TlsConfig{Transport: &opensearchv1.TlsConfigTransport{Generate: true}}}
		masters, data = newSts("masters", 3, ""), newSts("data", 2, "")
		events = record.NewFakeRecorder(10)
	})

	It("stops a cluster with no work in flight", func() {
		underTest, replicas, err := reconcile(dataPod(pvcVolume))
		Expect(err).NotTo(HaveOccurred())
		Expect(underTest.StoppedMessage).NotTo(BeEmpty())
		Expect(underTest.WaitsFor).To(BeEmpty())
		Expect(replicas).To(Equal([]int32{0, 0}))
		Expect(events.Events).To(Receive(ContainSubstring("Stopping the cluster")))
	})

	DescribeTable("lets work in flight finish first",
		func(waitsFor string, mutate func(), extra ...client.Object) {
			mutate()
			before := []int32{*masters.Spec.Replicas, *data.Spec.Replicas}
			underTest, replicas, err := reconcile(extra...)
			Expect(err).NotTo(HaveOccurred())
			Expect(underTest.StoppedMessage).To(BeEmpty())
			Expect(underTest.WaitsFor).To(ContainSubstring(waitsFor))
			Expect(replicas).To(Equal(before))
		},
		Entry("bootstrap", "bootstrap", func() { cluster.Status.Initialized = false }),
		Entry("bootstrap pod not removed yet", "bootstrap pod", func() {}, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: builders.BootstrapPodName(&opensearchv1.OpenSearchCluster{ObjectMeta: metav1.ObjectMeta{Name: "test"}}), Namespace: "test"}}),
		Entry("upgrade", "upgrading node pool data", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Upgrader", Description: "data", Status: "Upgrading"}}
			data.Status.ReadyReplicas = 0 // only the masters are ready
		}),
		Entry("upgrade that has no status yet", "upgrade of node pool data", func() {
			data.Spec.Template.Spec.Containers[0].Image = image("2.19.4")
			data.Status.UpdatedReplicas = 1
		}),
		Entry("upgrade that the StatefulSet controller has not seen yet", "upgrade of node pool data", func() {
			data.Spec.Template.Spec.Containers[0].Image = image("2.19.4")
			data.Generation = 1
		}),
		Entry("rolling restart", "rolling restart", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "RollingRestart", Status: "InProgress"}}
		}),
		Entry("securityconfig update that changes the admin password", "securityconfig update", func() {
			cluster.Status.Health = opensearchv1.OpenSearchUnknownHealth
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Securityconfig", Status: "Running"}}
		}),
		Entry("drain", "scale-down of node pool data", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{
				{Component: "Scaler", Description: "masters", Status: "Waiting"},
				{Component: "Scaler", Description: "data", Status: "Drained"},
			}
		}),
		Entry("securityconfig job while the StatefulSets have no status yet", "securityconfig update", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Securityconfig", Status: "Running"}}
			masters.Status, masters.Generation = appsv1.StatefulSetStatus{}, 1
			data.Status, data.Generation = appsv1.StatefulSetStatus{}, 1
		}),
		Entry("drain of a scale-down that was reverted", "scale-down of node pool data", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Scaler", Description: "data", Status: "Excluded"}}
		}),
		Entry("scale-down that has not started draining", "scale-down of node pool data", func() {
			cluster.Spec.NodePools[1].Replicas = 1
			data.Status.Replicas = 1 // one pod is not created yet
		}),
		Entry("removed node that is still shutting down", "scale-down of node pool data", func() { data.Status.Replicas = 3 }),
		Entry("node pool being removed", "removal of node pool data", func() { cluster.Spec.NodePools = cluster.Spec.NodePools[:1] }),
		Entry("change from emptyDir to a PVC", "storage change of node pool data", func() {}, dataPod(emptyDirVolume)),
		Entry("change from emptyDir to hostPath", "storage change of node pool data",
			func() { data.Spec.Template.Spec.Volumes = hostPathVolume }, dataPod(emptyDirVolume)),
		Entry("change from a PVC to hostPath", "storage change of node pool data",
			func() { data.Spec.Template.Spec.Volumes = hostPathVolume }, dataPod(pvcVolume)),
		Entry("StatefulSet deleted to be created again", "recreation of the StatefulSet of node pool data",
			func() { beingDeleted(data, 0) }, dataPod(pvcVolume)),
	)

	DescribeTable("does not wait for work that cannot finish because no node is ready",
		func(work ...opensearchv1.ComponentStatus) {
			masters.Status.ReadyReplicas, data.Status.ReadyReplicas = 0, 0
			data.Spec.Template.Spec.Containers[0].Image = image("2.19.4")
			data.Status.UpdatedReplicas = 0
			cluster.Status.ComponentsStatus = work
			_, replicas, err := reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(replicas).To(Equal([]int32{0, 0}))
		},
		Entry("upgrade", opensearchv1.ComponentStatus{Component: "Upgrader", Description: "data", Status: "Upgrading"}),
		Entry("rolling restart", opensearchv1.ComponentStatus{Component: "RollingRestart", Status: "InProgress"}),
		Entry("securityconfig update", opensearchv1.ComponentStatus{Component: "Securityconfig", Status: "Running"}),
		Entry("reverted drain", opensearchv1.ComponentStatus{Component: "Scaler", Description: "data", Status: "Excluded"}),
		Entry("exclusion of a node that is already gone", opensearchv1.ComponentStatus{Component: "Scaler", Description: "masters", Status: "Drained"}),
	)

	DescribeTable("does not wait for work that leaves nothing behind in the cluster",
		func(mutate func(), extra ...client.Object) {
			mutate()
			_, replicas, err := reconcile(extra...)
			Expect(err).NotTo(HaveOccurred())
			Expect(replicas).To(Equal([]int32{0, 0}))
		},
		Entry("scale-up waiting for pods", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Scaler", Description: "data", Status: "Waiting"}}
		}),
		Entry("failed securityconfig job", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Securityconfig", Status: "Failed"}}
		}),
		Entry("status left over from a securityconfig job after the security plugin was disabled", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Securityconfig", Status: "Running"}}
			cluster.Spec.Security = nil
		}),
		Entry("new version that came together with the stop", func() { cluster.Spec.General.Version = "2.19.4" }),
		Entry("change of a custom image, whose tag is not the version", func() {
			data.Spec.Template.Spec.Containers[0].Image = "example.com/custom-opensearch:1"
			data.Status.UpdatedReplicas = 0
		}),
		Entry("version in the status that is wrong, while all nodes run the one in the spec", func() { cluster.Status.Version = "2.19.33" }),
		Entry("status left over from a removed node pool", func() {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Scaler", Description: "removed", Status: "Drained"}}
		}),
		Entry("node pool that was never created", func() {
			cluster.Spec.NodePools = append(cluster.Spec.NodePools, opensearchv1.NodePool{Component: "new", Replicas: 1})
		}),
		Entry("pods that a deleted cluster of the same name leaves behind", func() {
			cluster.Spec.NodePools = append(cluster.Spec.NodePools, opensearchv1.NodePool{Component: "new", Replicas: 1})
		}, beingDeleted(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-new-0", Namespace: "test"}}, 0)),
	)

	It("finishes a stop that only reached some StatefulSets, whatever the status says", func() {
		masters = newSts("masters", 0, "3")
		cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "RollingRestart", Status: "InProgress"}}
		_, replicas, err := reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(replicas).To(Equal([]int32{0, 0}))
		Expect(events.Events).NotTo(Receive(), "the stop was already reported")
	})

	DescribeTable("refuses to stop a cluster with emptyDir data",
		func(mutate func()) {
			mutate()
			underTest, replicas, err := reconcile()
			Expect(IsTerminal(err)).To(BeTrue(), "the other reconcilers must keep running")
			Expect(err).To(MatchError(ContainSubstring("node pool data uses emptyDir")))
			Expect(underTest.StoppedMessage).To(BeEmpty())
			Expect(replicas).To(Equal([]int32{3, 2}))
		},
		Entry("in the spec", func() {
			cluster.Spec.NodePools[1].Persistence = &opensearchv1.PersistenceConfig{
				PersistenceSource: opensearchv1.PersistenceSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}
		}),
		Entry("still in the StatefulSet", func() { data.Spec.Template.Spec.Volumes = emptyDirVolume }),
	)

	DescribeTable("keeps the volumes and lets whenDeleted follow the spec",
		func(spec *appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy, whenDeleted appsv1.PersistentVolumeClaimRetentionPolicyType) {
			cluster.Spec.General.PersistentVolumeClaimRetentionPolicy = spec
			data.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
				WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
			}
			_, _, err := reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Get(context.Background(), client.ObjectKeyFromObject(data), data)).To(Succeed())
			Expect(data.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))
			Expect(data.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted).To(Equal(whenDeleted))
		},
		Entry("unchanged", &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenDeleted: "Delete", WhenScaled: "Delete"}, appsv1.DeletePersistentVolumeClaimRetentionPolicyType),
		Entry("changed together with the stop", &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenDeleted: "Retain", WhenScaled: "Delete"}, appsv1.RetainPersistentVolumeClaimRetentionPolicyType),
		Entry("removed together with the stop", nil, appsv1.RetainPersistentVolumeClaimRetentionPolicyType),
	)

	DescribeTable("only stops the Dashboards that belong to the cluster",
		func(owner types.UID, expected int) {
			dashboards := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dashboards", Namespace: "test", OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "opensearch.org/v1", Kind: "OpenSearchCluster", Name: "test", UID: owner, Controller: ptr.To(true)},
				}},
				Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
			}
			_, _, err := reconcile(dashboards)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Get(context.Background(), client.ObjectKeyFromObject(dashboards), dashboards)).To(Succeed())
			Expect(dashboards.Spec.Replicas).To(HaveValue(BeEquivalentTo(expected)))
		},
		Entry("own Deployment", types.UID("cluster-uid"), 0),
		Entry("Deployment of the same name with another owner", types.UID("other-uid"), 2),
	)

	Describe("starting", func() {
		BeforeEach(func() {
			cluster.Spec.Stopped = false
			masters, data = newSts("masters", 0, "3"), newSts("data", 0, "2")
		})

		It("goes straight to the replicas in the spec", func() {
			cluster.Spec.NodePools[1].Replicas = 4
			underTest, replicas, err := reconcile()
			Expect(err).NotTo(HaveOccurred())
			Expect(underTest.StoppedMessage).To(BeEmpty())
			Expect(replicas).To(Equal([]int32{3, 4}))
		})

		DescribeTable("refuses while nodes that hold votes or shards would be missing",
			func(mutate func(), message string) {
				mutate()
				underTest, replicas, err := reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(underTest.StoppedMessage).To(ContainSubstring(message))
				Expect(replicas).To(Equal([]int32{0, 0}))
			},
			Entry("replicas lowered", func() { cluster.Spec.NodePools[1].Replicas = 1 }, "node pool data had 2 replicas when it was stopped and has 1 in the spec"),
			Entry("node pool removed", func() { cluster.Spec.NodePools = cluster.Spec.NodePools[:1] }, "node pool data had 2 replicas when it was stopped and has 0 in the spec"),
		)

		// A pod that is still there is created again from whatever template the StatefulSet has by then.
		DescribeTable("waits for the old pods, but not for a pod on a dead node",
			func(gracePeriod time.Duration, expected []int32) {
				underTest, replicas, err := reconcile(beingDeleted(dataPod(pvcVolume), gracePeriod))
				Expect(err).NotTo(HaveOccurred())
				Expect(underTest.StoppedMessage != "").To(Equal(expected[0] == 0))
				Expect(replicas).To(Equal(expected))
			},
			Entry("pod shutting down", time.Minute, []int32{0, 0}),
			Entry("pod killed at the end of its grace period", -time.Second, []int32{0, 0}),
			Entry("pod on a dead node", -time.Minute, []int32{3, 2}),
		)

		DescribeTable("only takes the images and the command from the spec if the stop interrupted the upgrade of the node pool",
			func(stoppedWith, spec, wantMasters, wantData string, status ...opensearchv1.ComponentStatus) {
				cluster.Spec.General.Version = spec
				cluster.Spec.General.Monitoring.Enable = true // installs a plugin for the version
				cluster.Status.ComponentsStatus = status
				for _, sts := range []*appsv1.StatefulSet{masters, data} {
					sts.Spec.Template.Spec.Containers = []corev1.Container{
						{Name: "opensearch", Image: image(stoppedWith), Command: []string{"plugin-" + stoppedWith}}, {Name: "sidecar", Image: "sidecar"},
					}
					sts.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "init"}, {Name: "keystore", Image: image(stoppedWith)}}
				}
				_, _, err := reconcile()
				Expect(err).NotTo(HaveOccurred())
				for sts, version := range map[*appsv1.StatefulSet]string{masters: wantMasters, data: wantData} {
					Expect(c.Get(context.Background(), client.ObjectKeyFromObject(sts), sts)).To(Succeed())
					Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(image(version)))
					Expect(sts.Spec.Template.Spec.Containers[0].Command).To(ContainElement(ContainSubstring(version)))
					Expect(sts.Spec.Template.Spec.Containers[1].Image).To(Equal("sidecar"))
					Expect(sts.Spec.Template.Spec.InitContainers[0].Image).To(Equal("init"))
					Expect(sts.Spec.Template.Spec.InitContainers[1].Image).To(Equal(image(version)))
				}
			},
			// The cluster runs 2.19.3. Stopped with, version in the spec, expected for the masters and for the data nodes.
			Entry("new version that came with the stop", "2.19.3", "2.19.4", "2.19.3", "2.19.3"),
			Entry("status left over from an upgrade that was taken back before the stop", "2.19.3", "2.19.4", "2.19.3", "2.19.3",
				opensearchv1.ComponentStatus{Component: "Upgrader", Description: "data", Status: "Upgrading"}),
			Entry("upgrade that was taken back", "2.19.4", "2.19.3", "2.19.3", "2.19.3",
				opensearchv1.ComponentStatus{Component: "Upgrader", Description: "data", Status: "Upgrading"}),
			Entry("upgrade that was taken back before it had a status", "2.19.4", "2.19.3", "2.19.3", "2.19.3"),
			Entry("upgrade that was taken back after the data nodes, which come first, were done", "2.19.4", "2.19.3", "2.19.3", "2.19.4",
				opensearchv1.ComponentStatus{Component: "Upgrader", Description: "data", Status: "Upgraded"},
				opensearchv1.ComponentStatus{Component: "Upgrader", Description: "masters", Status: "Upgrading"}),
			Entry("upgrade to another version", "2.19.30", "2.19.4", "2.19.4", "2.19.4"),
			Entry("digest that an admission webhook adds to the image", "2.19.3@sha256:0123", "2.19.4", "2.19.3@sha256:0123", "2.19.3@sha256:0123"),
		)

		DescribeTable("only takes a custom image from the spec if the stop interrupted an upgrade",
			func(stoppedWith string, customImage *string, want string) {
				cluster.Spec.General.ImageSpec = &opensearchv1.ImageSpec{Image: customImage}
				data.Spec.Template.Spec.Containers[0].Image = stoppedWith
				_, _, err := reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(c.Get(context.Background(), client.ObjectKeyFromObject(data), data)).To(Succeed())
				Expect(data.Spec.Template.Spec.Containers[0].Image).To(Equal(want))
			},
			Entry("upgrade that was taken back together with a new custom image", image("2.19.4"), ptr.To("example.com/custom-opensearch:1"), "example.com/custom-opensearch:1"),
			Entry("custom image removed", "example.com/custom-opensearch:1", nil, "example.com/custom-opensearch:1"),
			Entry("custom image changed", "example.com/opensearch:2.19.3-1", ptr.To("example.com/opensearch:2.19.3-2"), "example.com/opensearch:2.19.3-1"),
		)

		It("keeps the other reconcilers away from the StatefulSets until the pods are created", func() {
			started := newSts("data", 2, "")
			started.Generation, started.Status.ObservedGeneration = 3, 2
			start := func() bool {
				c = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(started).WithStatusSubresource(started).Build()
				result, err := NewStopReconciler(c, context.Background(), events, cluster).Start()
				Expect(err).NotTo(HaveOccurred())
				return result.Requeue
			}
			Expect(start()).To(BeTrue())
			started.Status.ObservedGeneration = 3
			Expect(start()).To(BeFalse())
		})
	})

	It("counts a cluster that is created over existing volumes with stopped set as stopped", func() {
		c = fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		underTest := NewStopReconciler(c, context.Background(), events, cluster)
		result, err := underTest.Stop()
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Requeue).To(BeTrue())
		Expect(underTest.StoppedMessage).NotTo(BeEmpty())
		Expect(events.Events).NotTo(Receive(), "every pass would repeat the event")
	})

	It("does nothing for a cluster that is not stopped", func() {
		cluster.Spec.Stopped = false
		underTest, replicas, err := reconcile()
		Expect(err).NotTo(HaveOccurred())
		Expect(underTest.StoppedMessage).To(BeEmpty())
		Expect(replicas).To(Equal([]int32{3, 2}))
	})
})
