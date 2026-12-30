package util

import (
	"net"
	"strings"
	"time"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// EvictedNodeGrace is how long a started pod must be missing from
	// _cat/nodes, without a break, before the operator deletes it. A node that
	// drops out and rejoins quickly is left alone.
	EvictedNodeGrace = 5 * time.Minute

	// EvictedNodeObservationGap is how long the operator can go without seeing
	// a missing pod before the five-minute wait starts over. One failed
	// _cat/nodes call is shorter than this.
	EvictedNodeObservationGap = 2 * time.Minute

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

// Absence is when a pod UID was first and last seen missing.
type Absence struct {
	First time.Time
	Last  time.Time
}

// AbsentSince records the first and last time each pod UID was seen missing.
type AbsentSince map[types.UID]Absence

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
// A pod counts as present when _cat/nodes lists its IP or its name. A custom
// node.name hides the pod name, and a pool override of network.publish_host
// hides the pod IP, so either match is enough to keep a healthy pod.
//
// absent records the first and last time each pod UID was seen missing. A pod
// is deleted only after it has been missing for grace, with no unchecked gap
// longer than EvictedNodeObservationGap, and only while its OpenSearch
// container has Started. An unstarted container drops the recorded times.
// skip is an optional set of pod names that must be left alone.
//
// The node list is trusted only when it has an elected cluster manager and
// already contains a strict majority of the expected pods. A wedged node can
// still answer _cat/nodes from a frozen cluster state; that answer either
// still lists every node, or it is not a majority, and neither case deletes
// a pod. At most one pod is returned: the one that has been missing the longest.
func SelectEvictedPod(pods []corev1.Pod, nodes []responses.CatNodesResponse, expected []string, now time.Time, grace time.Duration, absent AbsentSince, skip map[string]struct{}) string {
	if len(expected) == 0 || !hasElectedMaster(nodes) {
		return ""
	}

	memberIPs := make(map[string]struct{}, len(nodes))
	memberNames := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		if ip := canonicalIP(node.Ip); ip != "" {
			memberIPs[ip] = struct{}{}
		}
		if node.Name != "" {
			memberNames[node.Name] = struct{}{}
		}
	}

	podsByName := make(map[string]*corev1.Pod, len(pods))
	liveUIDs := make(map[types.UID]struct{}, len(pods))
	for i := range pods {
		podsByName[pods[i].Name] = &pods[i]
		if pods[i].UID != "" {
			liveUIDs[pods[i].UID] = struct{}{}
		}
	}

	visible := 0
	for _, name := range expected {
		pod, ok := podsByName[name]
		if !ok {
			continue
		}
		if podListed(pod, memberIPs, memberNames) {
			visible++
		}
	}
	// Strict majority of the expected set. visible*2 == len is a tie, which is
	// not enough to tell a healthy survivor from a stale single-node answer.
	if visible*2 <= len(expected) {
		return ""
	}

	for uid := range absent {
		if _, ok := liveUIDs[uid]; !ok {
			delete(absent, uid)
		}
	}

	var oldest string
	var oldestAbsent time.Time
	for i := range pods {
		pod := &pods[i]
		if !expectedPod(pod.Name, expected) || pod.DeletionTimestamp != nil {
			continue
		}
		if podListed(pod, memberIPs, memberNames) {
			if pod.UID != "" {
				delete(absent, pod.UID)
			}
			continue
		}
		if !containerStarted(pod, opensearchContainerName) {
			if pod.UID != "" {
				delete(absent, pod.UID)
			}
			continue
		}
		if _, skipped := skip[pod.Name]; skipped {
			continue
		}
		if absent == nil || pod.UID == "" {
			continue
		}
		entry, seen := absent[pod.UID]
		if !seen || now.Sub(entry.Last) > EvictedNodeObservationGap {
			absent[pod.UID] = Absence{First: now, Last: now}
			continue
		}
		entry.Last = now
		absent[pod.UID] = entry
		if now.Sub(entry.First) < grace {
			continue
		}
		if oldest == "" || entry.First.Before(oldestAbsent) || (entry.First.Equal(oldestAbsent) && pod.Name < oldest) {
			oldest = pod.Name
			oldestAbsent = entry.First
		}
	}
	return oldest
}

// SkipEmptyDirRestart is true when deleting an emptyDir pod could destroy the
// last copy of a shard. That is the case when cluster health is red or unknown.
func SkipEmptyDirRestart(health opensearchv1.OpenSearchHealth) bool {
	return health == opensearchv1.OpenSearchRedHealth || health == opensearchv1.OpenSearchUnknownHealth || health == ""
}

// EmptyDirPodNames returns the expected pods that belong to an emptyDir pool.
func EmptyDirPodNames(cr *opensearchv1.OpenSearchCluster, pods []corev1.Pod) map[string]struct{} {
	names := make(map[string]struct{})
	if cr == nil {
		return names
	}
	emptyDirPools := make(map[string]struct{})
	for i := range cr.Spec.NodePools {
		pool := &cr.Spec.NodePools[i]
		if pool.Persistence != nil && pool.Persistence.EmptyDir != nil {
			emptyDirPools[pool.Component] = struct{}{}
		}
	}
	if len(emptyDirPools) == 0 {
		return names
	}
	for i := range pods {
		pod := &pods[i]
		component := pod.Labels[helpers.NodePoolLabel]
		if _, ok := emptyDirPools[component]; ok {
			names[pod.Name] = struct{}{}
		}
	}
	return names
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

func containerStarted(pod *corev1.Pod, container string) bool {
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		if status.Name != container {
			continue
		}
		return status.Started != nil && *status.Started
	}
	return false
}

func podListed(pod *corev1.Pod, memberIPs, memberNames map[string]struct{}) bool {
	if _, ok := memberNames[pod.Name]; ok {
		return true
	}
	return podListedByIP(pod, memberIPs)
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
