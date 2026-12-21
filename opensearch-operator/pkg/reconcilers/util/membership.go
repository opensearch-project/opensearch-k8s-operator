package util

import (
	"net"
	"strings"
	"time"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	corev1 "k8s.io/api/core/v1"
)

const (
	// EvictedNodeGrace is how long the OpenSearch container must have been running
	// before a pod that is missing from the cluster is restarted. A node that is
	// still joining stays under this.
	EvictedNodeGrace = 5 * time.Minute

	opensearchContainerName = "opensearch"

	// Component names and statuses written by the scaler, upgrader, and rolling
	// restart reconcilers. Membership restarts pause while any of those are active.
	componentScaler         = "Scaler"
	componentRollingRestart = "RollingRestart"
	componentUpgrader       = "Upgrader"
	rollingRestartActive    = "InProgress"
	upgradePending          = "Pending"
	upgradeActive           = "Upgrading"
)

// MembershipCheckPaused reports whether restarting an absent node would race
// bootstrap, a scale, an upgrade, or a rolling restart.
func MembershipCheckPaused(cr *opensearchv1.OpenSearchCluster) bool {
	if cr == nil || !cr.Status.Initialized {
		return true
	}
	if cr.Status.Phase == opensearchv1.PhaseUpgrading {
		return true
	}
	if cr.Status.Version != "" && cr.Status.Version != cr.Spec.General.Version {
		return true
	}
	for _, cs := range cr.Status.ComponentsStatus {
		switch cs.Component {
		case componentScaler:
			return true
		case componentRollingRestart:
			if cs.Status == rollingRestartActive {
				return true
			}
		case componentUpgrader:
			if cs.Status == upgradePending || cs.Status == upgradeActive {
				return true
			}
		}
	}
	return false
}

// SelectEvictedPod returns the pod to delete because the cluster manager no
// longer lists it, or "" when none should be restarted.
//
// Match pods to _cat/nodes by IP. A custom node.name from additionalConfig or
// from a dotted env var would otherwise make a healthy pod look missing.
//
// The node list is trusted only when it has an elected cluster manager and
// already contains a strict majority of the expected pods. A wedged node can
// still answer _cat/nodes from a frozen cluster state; that answer either
// still lists every node, or it is not a majority, and neither case deletes
// a pod. At most one pod is returned: the one whose OpenSearch container has
// been running the longest.
func SelectEvictedPod(pods []corev1.Pod, nodes []responses.CatNodesResponse, expected []string, now time.Time, grace time.Duration) string {
	if len(expected) == 0 || !hasElectedMaster(nodes) {
		return ""
	}

	members := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		if ip := canonicalIP(node.Ip); ip != "" {
			members[ip] = struct{}{}
		}
	}

	podsByName := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		podsByName[pods[i].Name] = &pods[i]
	}

	visible := 0
	for _, name := range expected {
		pod, ok := podsByName[name]
		if !ok {
			continue
		}
		if podListedByIP(pod, members) {
			visible++
		}
	}
	// Strict majority of the expected set. visible*2 == len is a tie, which is
	// not enough to tell a healthy survivor from a stale single-node answer.
	if visible*2 <= len(expected) {
		return ""
	}

	var oldest string
	var oldestStart time.Time
	for i := range pods {
		pod := &pods[i]
		if !expectedPod(pod.Name, expected) || pod.DeletionTimestamp != nil {
			continue
		}
		if len(podAddresses(pod)) == 0 || podListedByIP(pod, members) {
			continue
		}
		started, ok := containerStartedAt(pod, opensearchContainerName)
		if !ok || now.Sub(started) < grace {
			continue
		}
		if oldest == "" || started.Before(oldestStart) || (started.Equal(oldestStart) && pod.Name < oldest) {
			oldest = pod.Name
			oldestStart = started
		}
	}
	return oldest
}

func hasElectedMaster(nodes []responses.CatNodesResponse) bool {
	for _, node := range nodes {
		if node.ElectedClusterManager() && (node.Name != "" || canonicalIP(node.Ip) != "") {
			return true
		}
	}
	return false
}

func expectedPod(name string, expected []string) bool {
	for _, candidate := range expected {
		if candidate == name {
			return true
		}
	}
	return false
}

func containerStartedAt(pod *corev1.Pod, container string) (time.Time, bool) {
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		if status.Name != container || status.State.Running == nil || status.State.Running.StartedAt.IsZero() {
			continue
		}
		return status.State.Running.StartedAt.Time, true
	}
	return time.Time{}, false
}

func podListedByIP(pod *corev1.Pod, members map[string]struct{}) bool {
	for _, ip := range podAddresses(pod) {
		if _, ok := members[ip]; ok {
			return true
		}
	}
	return false
}

func podAddresses(pod *corev1.Pod) []string {
	seen := make(map[string]struct{}, 1+len(pod.Status.PodIPs))
	var ips []string
	add := func(value string) {
		ip := canonicalIP(value)
		if ip == "" {
			return
		}
		if _, ok := seen[ip]; ok {
			return
		}
		seen[ip] = struct{}{}
		ips = append(ips, ip)
	}
	add(pod.Status.PodIP)
	for _, podIP := range pod.Status.PodIPs {
		add(podIP.IP)
	}
	return ips
}

func canonicalIP(value string) string {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return ""
	}
	return ip.String()
}
