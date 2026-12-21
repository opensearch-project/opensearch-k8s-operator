package util

import (
	"encoding/json"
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
			nodes = append(nodes, responses.CatNodesResponse{Name: name, Ip: ipFor(name), Master: marker})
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

	It("keeps a healthy pod whose OpenSearch name does not match the pod name", func() {
		pods := []corev1.Pod{
			runningPod("cluster-data-0", old),
			runningPod("cluster-data-1", old),
			runningPod("cluster-data-2", old),
		}
		nodes := []responses.CatNodesResponse{
			{Name: "custom-manager", Ip: ipFor("cluster-data-0"), ClusterManager: "*"},
			{Name: "custom-data-1", Ip: ipFor("cluster-data-1"), ClusterManager: "-"},
			{Name: "custom-data-2", Ip: ipFor("cluster-data-2"), ClusterManager: "-"},
		}
		Expect(SelectEvictedPod(pods, nodes, expected, now, grace)).To(BeEmpty())
	})

	It("restarts a custom-named pod whose IP is missing from a majority view", func() {
		pods := []corev1.Pod{
			runningPod("cluster-data-0", old),
			runningPod("cluster-data-1", old),
			runningPod("cluster-data-2", old),
		}
		nodes := []responses.CatNodesResponse{
			{Name: "pool-a-0", Ip: ipFor("cluster-data-0"), ClusterManager: "*"},
			{Name: "pool-a-1", Ip: ipFor("cluster-data-1"), ClusterManager: "-"},
		}
		Expect(SelectEvictedPod(pods, nodes, expected, now, grace)).To(Equal("cluster-data-2"))
	})

	DescribeTable("restarts nobody",
		func(pods []corev1.Pod, nodes []responses.CatNodesResponse, names []string) {
			Expect(SelectEvictedPod(pods, nodes, names, now, grace)).To(BeEmpty())
		},
		Entry("when the view has no elected cluster manager",
			[]corev1.Pod{runningPod("cluster-data-2", old)},
			[]responses.CatNodesResponse{
				{Name: "cluster-data-0", Ip: ipFor("cluster-data-0"), Master: "-"},
				{Name: "cluster-data-1", Ip: ipFor("cluster-data-1"), Master: "-"},
			},
			expected,
		),
		Entry("when every expected node is present",
			[]corev1.Pod{runningPod("cluster-data-0", old), runningPod("cluster-data-1", old), runningPod("cluster-data-2", old)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1", "cluster-data-2"),
			expected,
		),
		Entry("when the absent pod has not been running for the grace period",
			[]corev1.Pod{runningPod("cluster-data-0", old), runningPod("cluster-data-1", old), runningPod("cluster-data-2", young)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1"),
			expected,
		),
		Entry("when the absent pod is already deleting",
			[]corev1.Pod{runningPod("cluster-data-0", old), runningPod("cluster-data-1", old), deletingPod("cluster-data-2", old, now)},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1"),
			expected,
		),
		Entry("when the view is not a strict majority",
			[]corev1.Pod{runningPod("cluster-data-0", old), runningPod("cluster-data-1", old), runningPod("cluster-data-2", old)},
			members("cluster-data-0", "cluster-data-0"),
			expected,
		),
		Entry("when the only absent pod is the bootstrap pod",
			[]corev1.Pod{
				runningPod("cluster-data-0", old),
				runningPod("cluster-data-1", old),
				runningPod("cluster-data-2", old),
				runningPod("cluster-bootstrap-0", old),
			},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1", "cluster-data-2"),
			expected,
		),
		Entry("when nothing is expected",
			[]corev1.Pod{runningPod("cluster-data-0", old)},
			members("cluster-data-0", "cluster-data-0"),
			nil,
		),
		Entry("when the absent pod has no IP yet",
			[]corev1.Pod{
				runningPod("cluster-data-0", old),
				runningPod("cluster-data-1", old),
				podWithoutIP("cluster-data-2", old),
			},
			members("cluster-data-0", "cluster-data-0", "cluster-data-1"),
			expected,
		),
	)
})

var _ = Describe("CatNodes JSON", func() {
	It("decodes a real OpenSearch 2.x _cat/nodes response and sees the elected manager", func() {
		// OpenSearch 2.19 _cat/nodes JSON uses cluster_manager for the elected node.
		raw := []byte(`[
			{"ip":"10.0.0.10","heap.percent":"31","ram.percent":"32","cpu":"0","load_1m":"0.00","load_5m":"0.00","load_15m":"0.00","node.role":"dimr","cluster_manager":"*","name":"cluster-data-0"},
			{"ip":"10.0.0.11","heap.percent":"28","ram.percent":"40","cpu":"1","load_1m":"0.01","load_5m":"0.00","load_15m":"0.00","node.role":"dimr","cluster_manager":"-","name":"cluster-data-1"}
		]`)
		var nodes []responses.CatNodesResponse
		Expect(json.Unmarshal(raw, &nodes)).To(Succeed())
		Expect(nodes).To(HaveLen(2))
		Expect(nodes[0].Master).To(BeEmpty())
		Expect(nodes[0].ClusterManager).To(Equal("*"))
		Expect(nodes[0].Ip).To(Equal("10.0.0.10"))
		Expect(hasElectedMaster(nodes)).To(BeTrue())

		now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
		pods := []corev1.Pod{
			runningPod("cluster-data-0", now.Add(-10*time.Minute)),
			runningPod("cluster-data-1", now.Add(-10*time.Minute)),
			runningPod("cluster-data-2", now.Add(-10*time.Minute)),
		}
		expected := []string{"cluster-data-0", "cluster-data-1", "cluster-data-2"}
		Expect(SelectEvictedPod(pods, nodes, expected, now, EvictedNodeGrace)).To(Equal("cluster-data-2"))
	})

	It("still treats a 1.x master column as the elected manager", func() {
		raw := []byte(`[{"ip":"10.0.0.10","master":"*","name":"cluster-data-0"}]`)
		var nodes []responses.CatNodesResponse
		Expect(json.Unmarshal(raw, &nodes)).To(Succeed())
		Expect(nodes[0].Master).To(Equal("*"))
		Expect(hasElectedMaster(nodes)).To(BeTrue())
	})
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

func ipFor(name string) string {
	switch name {
	case "cluster-data-0":
		return "10.0.0.10"
	case "cluster-data-1":
		return "10.0.0.11"
	case "cluster-data-2":
		return "10.0.0.12"
	case "cluster-data-3":
		return "10.0.0.13"
	case "cluster-data-4":
		return "10.0.0.14"
	case "cluster-bootstrap-0":
		return "10.0.0.99"
	default:
		return ""
	}
}

func runningPod(name string, started time.Time) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.PodStatus{
			PodIP: ipFor(name),
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "opensearch",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)},
				},
			}},
		},
	}
}

func podWithoutIP(name string, started time.Time) corev1.Pod {
	pod := runningPod(name, started)
	pod.Status.PodIP = ""
	return pod
}

func deletingPod(name string, started, deleted time.Time) corev1.Pod {
	pod := runningPod(name, started)
	stamp := metav1.NewTime(deleted)
	pod.DeletionTimestamp = &stamp
	return pod
}
