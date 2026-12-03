package util

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("SelectEvictedPod", func() {
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	grace := EvictedNodeGrace
	expected := []string{"cluster-data-0", "cluster-data-1", "cluster-data-2"}
	old := now.Add(-10 * time.Minute)
	young := now.Add(-time.Minute)

	members := func(master string, names ...string) []responses.CatNodesResponse {
		nodes := make([]responses.CatNodesResponse, 0, len(names))
		for _, name := range names {
			marker := "-"
			if name == master {
				marker = "*"
			}
			nodes = append(nodes, responses.CatNodesResponse{Name: name, Master: marker})
		}
		return nodes
	}

	It("restarts the node a majority view no longer lists", func() {
		pods := []corev1.Pod{
			runningPod("cluster-data-0", old),
			runningPod("cluster-data-1", old),
			runningPod("cluster-data-2", old),
		}
		got := SelectEvictedPod(pods, members("cluster-data-0", "cluster-data-0", "cluster-data-1"), expected, now, grace)
		Expect(got).To(Equal("cluster-data-2"))
	})

	It("restarts the pod that has been running the longest when two are absent", func() {
		pods := []corev1.Pod{
			runningPod("cluster-data-1", now.Add(-8*time.Minute)),
			runningPod("cluster-data-2", now.Add(-30*time.Minute)),
		}
		five := []string{"cluster-data-0", "cluster-data-1", "cluster-data-2", "cluster-data-3", "cluster-data-4"}
		nodes := members("cluster-data-0", "cluster-data-0", "cluster-data-3", "cluster-data-4")
		pods = append(pods, runningPod("cluster-data-0", old), runningPod("cluster-data-3", old), runningPod("cluster-data-4", old))
		Expect(SelectEvictedPod(pods, nodes, five, now, grace)).To(Equal("cluster-data-2"))
	})

	DescribeTable("restarts nobody",
		func(pods []corev1.Pod, nodes []responses.CatNodesResponse, names []string) {
			Expect(SelectEvictedPod(pods, nodes, names, now, grace)).To(BeEmpty())
		},
		Entry("when the view has no elected cluster manager",
			[]corev1.Pod{runningPod("cluster-data-2", old)},
			[]responses.CatNodesResponse{{Name: "cluster-data-0", Master: "-"}, {Name: "cluster-data-1", Master: "-"}},
			expected,
		),
		Entry("when every expected node is present",
			[]corev1.Pod{runningPod("cluster-data-0", old), runningPod("cluster-data-1", old), runningPod("cluster-data-2", old)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1", "cluster-data-2"),
			expected,
		),
		Entry("when the absent pod has not been running for the grace period",
			[]corev1.Pod{runningPod("cluster-data-2", young)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1"),
			expected,
		),
		Entry("when the absent pod is already deleting",
			[]corev1.Pod{deletingPod("cluster-data-2", old, now)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1"),
			expected,
		),
		Entry("when the view is not a strict majority",
			[]corev1.Pod{runningPod("cluster-data-1", old), runningPod("cluster-data-2", old)},
			members("cluster-data-0", "cluster-data-0"),
			expected,
		),
		Entry("when the only absent pod is the bootstrap pod",
			[]corev1.Pod{runningPod("cluster-bootstrap-0", old)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1", "cluster-data-2"),
			expected,
		),
		Entry("when nothing is expected",
			[]corev1.Pod{runningPod("cluster-data-0", old)},
			members("cluster-data-0", "cluster-data-0"),
			nil,
		),
	)
})

var _ = Describe("MembershipCheckPaused", func() {
	It("runs on an initialized cluster that is not changing", func() {
		Expect(MembershipCheckPaused(idleCluster())).To(BeFalse())
	})

	DescribeTable("pauses",
		func(mutate func(*opensearchv1.OpenSearchCluster)) {
			cluster := idleCluster()
			mutate(cluster)
			Expect(MembershipCheckPaused(cluster)).To(BeTrue())
		},
		Entry("before the cluster is initialized", func(cluster *opensearchv1.OpenSearchCluster) {
			cluster.Status.Initialized = false
		}),
		Entry("while the phase is upgrading", func(cluster *opensearchv1.OpenSearchCluster) {
			cluster.Status.Phase = opensearchv1.PhaseUpgrading
		}),
		Entry("while the spec version has not been reached", func(cluster *opensearchv1.OpenSearchCluster) {
			cluster.Spec.General.Version = "2.19.2"
			cluster.Status.Version = "2.19.1"
		}),
		Entry("while a scale is recorded", func(cluster *opensearchv1.OpenSearchCluster) {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Scaler", Status: "Running"}}
		}),
		Entry("while a rolling restart is in progress", func(cluster *opensearchv1.OpenSearchCluster) {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "RollingRestart", Status: "InProgress"}}
		}),
		Entry("while an upgrade is in progress", func(cluster *opensearchv1.OpenSearchCluster) {
			cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "Upgrader", Status: "Upgrading"}}
		}),
	)

	It("does not pause after a rolling restart has finished", func() {
		cluster := idleCluster()
		cluster.Status.ComponentsStatus = []opensearchv1.ComponentStatus{{Component: "RollingRestart", Status: "Finished"}}
		Expect(MembershipCheckPaused(cluster)).To(BeFalse())
	})
})

var _ = Describe("UsesCustomNodeName", func() {
	It("is false when node.name is unset", func() {
		Expect(UsesCustomNodeName(idleCluster())).To(BeFalse())
	})

	It("is true when the general config sets node.name", func() {
		cluster := idleCluster()
		cluster.Spec.General.AdditionalConfig = map[string]string{"node.name": "custom"}
		Expect(UsesCustomNodeName(cluster)).To(BeTrue())
	})

	It("is true when a node pool sets node.name", func() {
		cluster := idleCluster()
		cluster.Spec.NodePools = []opensearchv1.NodePool{{
			Component:        "data",
			AdditionalConfig: map[string]string{"node.name": "${HOSTNAME}"},
		}}
		Expect(UsesCustomNodeName(cluster)).To(BeTrue())
	})
})

func idleCluster() *opensearchv1.OpenSearchCluster {
	return &opensearchv1.OpenSearchCluster{
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{Version: "2.19.2"},
		},
		Status: opensearchv1.ClusterStatus{
			Phase:       opensearchv1.PhaseRunning,
			Initialized: true,
			Version:     "2.19.2",
		},
	}
}

func runningPod(name string, started time.Time) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "opensearch",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)},
				},
			}},
		},
	}
}

func deletingPod(name string, started, deleted time.Time) corev1.Pod {
	pod := runningPod(name, started)
	stamp := metav1.NewTime(deleted)
	pod.DeletionTimestamp = &stamp
	return pod
}
