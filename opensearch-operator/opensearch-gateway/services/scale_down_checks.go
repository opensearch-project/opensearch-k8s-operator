package services

import (
	"context"
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
)

const (
	settingNumberOfReplicas   = "index.number_of_replicas"
	settingAutoExpandReplicas = "index.auto_expand_replicas"
	settingDiskThreshold      = "cluster.routing.allocation.disk.threshold_enabled"
	settingHighWatermark      = "cluster.routing.allocation.disk.watermark.high"
	defaultHighWatermark      = "90%"
	unassignedAllocationNode  = "UNASSIGNED"
)

// allocationFilters are the _name filters a drain can be checked against without
// knowing the custom attributes of every node.
var allocationFilters = []string{"require", "include"}

// ScaleDownBlocker explains why a node can't be removed yet. Reason does not
// change from one pass to the next as long as the cause stays the same, so it
// can go into the status. Details carries current figures for the event.
type ScaleDownBlocker struct {
	Reason  string
	Details string
}

func (b ScaleDownBlocker) String() string {
	if b.Details == "" {
		return b.Reason
	}
	return b.Reason + " (" + b.Details + ")"
}

// ShardsOnNode returns the shard copies on nodeName, counting a relocating shard
// against its source node.
func ShardsOnNode(service *OsClusterClient, nodeName string) ([]responses.CatShardsResponse, error) {
	shards, err := service.CatShards([]string{"index", "shard", "prirep", "state", "node"})
	if err != nil {
		return nil, err
	}
	return shardsOnNodeFromResponse(shards, nodeName), nil
}

// LastCopyOnNode returns a shard copy on nodeName that has no started copy on any
// other node. Removing nodeName without moving it first loses that shard for
// good, even with number_of_replicas set to 0, because a removed node never
// comes back the way a restarted one does.
func LastCopyOnNode(service *OsClusterClient, nodeName string) (responses.CatShardsResponse, bool, error) {
	shards, err := service.CatShards([]string{"index", "shard", "prirep", "state", "node"})
	if err != nil {
		return responses.CatShardsResponse{}, false, err
	}
	shard, found := lastCopyOnNode(shards, nodeName)
	return shard, found, nil
}

// lastCopyOnNode ignores search replicas: they can't be promoted, so they neither
// count as a copy elsewhere nor hold anything the rest of the cluster lacks.
func lastCopyOnNode(shards []responses.CatShardsResponse, nodeName string) (responses.CatShardsResponse, bool) {
	type key struct{ index, shard string }
	startedElsewhere := map[key]bool{}
	for _, s := range shards {
		if s.PrimaryOrReplica == "s" {
			continue
		}
		if extractNodeName(s.NodeName) != nodeName && (s.State == "STARTED" || s.State == "RELOCATING") {
			startedElsewhere[key{s.Index, s.Shard}] = true
		}
	}
	for _, s := range shardsOnNodeFromResponse(shards, nodeName) {
		if s.PrimaryOrReplica != "s" && !startedElsewhere[key{s.Index, s.Shard}] {
			return s, true
		}
	}
	return responses.CatShardsResponse{}, false
}

// CheckDrainFeasible looks for the reasons a drain of nodeName could never
// finish: an index that needs more copies than there would be nodes left to hold
// them, a _name allocation filter that only the leaving node satisfies, or too
// little disk below the high watermark on the nodes that would remain. It
// returns nil when none applies. The checks are cheap and only catch the obvious
// cases. A drain that passes can still stall, which the stall warning reports.
func CheckDrainFeasible(ctx context.Context, service *OsClusterClient, nodeName string) (*ScaleDownBlocker, error) {
	onNode, err := ShardsOnNode(service, nodeName)
	if err != nil {
		return nil, err
	}
	indices := indicesOf(onNode)
	if len(indices) == 0 {
		return nil, nil
	}

	nodes, err := service.CatNodes()
	if err != nil {
		return nil, err
	}
	remaining := remainingDataNodes(nodes, nodeName)

	clusterSettings, err := service.GetEffectiveClusterSettings()
	if err != nil {
		return nil, err
	}
	settingNames := []string{settingNumberOfReplicas, settingAutoExpandReplicas}
	for _, filter := range allocationFilters {
		settingNames = append(settingNames, "index.routing.allocation."+filter+"._name")
	}
	indexSettings, err := service.GetIndexSettings(ctx, settingNames...)
	if err != nil {
		return nil, err
	}

	if blocker := replicaBlocker(indices, indexSettings, len(remaining)); blocker != nil {
		return blocker, nil
	}
	if blocker := allocationFilterBlocker(indices, indexSettings, clusterSettings, remaining); blocker != nil {
		return blocker, nil
	}

	allocation, err := service.CatAllocation()
	if err != nil {
		return nil, err
	}
	return diskBlocker(nodeName, remaining, allocation, clusterSettings), nil
}

// ExplainStuckShard asks OpenSearch why the copy of shard on nodeName is not
// moving and returns the first decider that said no, or "" if none did.
func ExplainStuckShard(service *OsClusterClient, shard responses.CatShardsResponse, nodeName string) (string, error) {
	shardNum, err := strconv.Atoi(shard.Shard)
	if err != nil {
		return "", fmt.Errorf("could not parse shard number for %s[%s]: %w", shard.Index, shard.Shard, err)
	}
	explain, err := service.GetAllocationExplainOnNode(shard.Index, shardNum, shard.PrimaryOrReplica == "p", nodeName)
	if err != nil {
		return "", err
	}
	return firstNoDecision(explain), nil
}

func firstNoDecision(explain responses.AllocationExplainResponse) string {
	for _, node := range explain.NodeAllocationDecisions {
		for _, decider := range node.Deciders {
			if strings.EqualFold(decider.Decision, "NO") {
				return fmt.Sprintf("%s[%d] cannot move to %s: [%s] %s", explain.Index, explain.Shard, node.Name, decider.Decider, decider.Explanation)
			}
		}
	}
	return ""
}

func indicesOf(shards []responses.CatShardsResponse) []string {
	seen := map[string]bool{}
	var indices []string
	for _, s := range shards {
		if s.PrimaryOrReplica == "s" || seen[s.Index] {
			continue
		}
		seen[s.Index] = true
		indices = append(indices, s.Index)
	}
	sort.Strings(indices)
	return indices
}

// remainingDataNodes lists the nodes other than leaving that can take over its
// shards: those sharing a shard-holding role (data, warm or search) with it.
func remainingDataNodes(nodes []responses.CatNodesResponse, leaving string) []string {
	holds := func(roles string) string {
		var out strings.Builder
		for _, r := range "dws" {
			if strings.ContainsRune(roles, r) {
				out.WriteRune(r)
			}
		}
		return out.String()
	}
	leavingRoles := "d"
	for _, n := range nodes {
		if n.Name == leaving && holds(n.NodeRole) != "" {
			leavingRoles = holds(n.NodeRole)
		}
	}
	var remaining []string
	for _, n := range nodes {
		if n.Name != leaving && strings.ContainsAny(n.NodeRole, leavingRoles) {
			remaining = append(remaining, n.Name)
		}
	}
	sort.Strings(remaining)
	return remaining
}

// requiredCopies is how many nodes an index wants its copies on. With
// auto_expand_replicas only the lower bound is binding: the upper one shrinks
// with the cluster.
func requiredCopies(settings map[string]string) (int, bool) {
	if expand := settings[settingAutoExpandReplicas]; expand != "" && expand != "false" {
		lower, _, found := strings.Cut(expand, "-")
		if !found {
			return 0, false
		}
		replicas, err := strconv.Atoi(lower)
		if err != nil {
			return 0, false
		}
		return replicas + 1, true
	}
	replicas := 1
	if value, ok := settings[settingNumberOfReplicas]; ok {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return 0, false
		}
		replicas = parsed
	}
	return replicas + 1, true
}

func replicaBlocker(indices []string, indexSettings map[string]map[string]string, remaining int) *ScaleDownBlocker {
	for _, index := range indices {
		settings, ok := indexSettings[index]
		if !ok {
			continue
		}
		copies, ok := requiredCopies(settings)
		if ok && copies > remaining {
			return &ScaleDownBlocker{Reason: fmt.Sprintf(
				"index %s needs %d copies on separate nodes but only %d node(s) that can hold them would remain. Lower its number_of_replicas or keep the node",
				index, copies, remaining)}
		}
	}
	return nil
}

func allocationFilterBlocker(indices []string, indexSettings map[string]map[string]string, clusterSettings map[string]string, remaining []string) *ScaleDownBlocker {
	for _, filter := range allocationFilters {
		setting := "cluster.routing.allocation." + filter + "._name"
		if value := clusterSettings[setting]; value != "" && !anyNodeMatches(value, remaining) {
			return &ScaleDownBlocker{Reason: fmt.Sprintf("%s is %q, which matches none of the nodes that would remain", setting, value)}
		}
	}
	for _, index := range indices {
		for _, filter := range allocationFilters {
			setting := "index.routing.allocation." + filter + "._name"
			if value := indexSettings[index][setting]; value != "" && !anyNodeMatches(value, remaining) {
				return &ScaleDownBlocker{Reason: fmt.Sprintf("index %s has %s set to %q, which matches none of the nodes that would remain", index, setting, value)}
			}
		}
	}
	return nil
}

// anyNodeMatches applies an allocation filter value: a comma-separated list of
// names where '*' is a wildcard.
func anyNodeMatches(filter string, nodes []string) bool {
	for _, pattern := range strings.Split(filter, ",") {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		for _, node := range nodes {
			if matched, err := path.Match(pattern, node); (err == nil && matched) || pattern == node {
				return true
			}
		}
	}
	return false
}

func diskBlocker(leaving string, remaining []string, allocation []responses.CatAllocationResponse, clusterSettings map[string]string) *ScaleDownBlocker {
	if strings.EqualFold(clusterSettings[settingDiskThreshold], "false") {
		return nil
	}
	watermark := clusterSettings[settingHighWatermark]
	if watermark == "" {
		watermark = defaultHighWatermark
	}
	stays := make(map[string]bool, len(remaining))
	for _, name := range remaining {
		stays[name] = true
	}
	var toMove, room int64
	for _, row := range allocation {
		if row.Node == unassignedAllocationNode {
			continue
		}
		if row.Node == leaving {
			toMove, _ = strconv.ParseInt(row.DiskIndices, 10, 64)
			continue
		}
		if !stays[row.Node] {
			continue
		}
		headroom, ok := headroomBelowWatermark(row, watermark)
		if !ok {
			// A row or watermark we can't read must not block a scale-down on its own.
			return nil
		}
		room += headroom
	}
	if toMove <= room {
		return nil
	}
	return &ScaleDownBlocker{
		Reason:  fmt.Sprintf("the nodes that would remain don't have room for the shards on %s below the high disk watermark (%s)", leaving, watermark),
		Details: fmt.Sprintf("%s to move, %s free", humanBytes(toMove), humanBytes(room)),
	}
}

// headroomBelowWatermark is how many bytes a node can still take before it
// crosses the high watermark, which is either a used-disk ratio ("90%", "0.9")
// or an amount of free space to keep ("300mb").
func headroomBelowWatermark(row responses.CatAllocationResponse, watermark string) (int64, bool) {
	used, errUsed := strconv.ParseInt(row.DiskUsed, 10, 64)
	total, errTotal := strconv.ParseInt(row.DiskTotal, 10, 64)
	avail, errAvail := strconv.ParseInt(row.DiskAvail, 10, 64)
	if errUsed != nil || errTotal != nil || errAvail != nil {
		return 0, false
	}
	var headroom int64
	if ratio, ok := parseWatermarkRatio(watermark); ok {
		headroom = int64(math.Floor(float64(total)*ratio)) - used
	} else {
		keepFree, ok := parseByteSize(watermark)
		if !ok {
			return 0, false
		}
		headroom = avail - keepFree
	}
	return max(headroom, 0), true
}

func parseWatermarkRatio(watermark string) (float64, bool) {
	value := strings.TrimSpace(watermark)
	if percent, found := strings.CutSuffix(value, "%"); found {
		parsed, err := strconv.ParseFloat(percent, 64)
		if err != nil {
			return 0, false
		}
		return parsed / 100, true
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || parsed > 1 {
		return 0, false
	}
	return parsed, true
}

// parseByteSize reads an OpenSearch byte size such as "500mb", "1.5g" or "1024".
func parseByteSize(value string) (int64, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	multipliers := []struct {
		suffix string
		factor float64
	}{
		{"pb", 1 << 50}, {"tb", 1 << 40}, {"gb", 1 << 30}, {"mb", 1 << 20}, {"kb", 1 << 10},
		{"p", 1 << 50}, {"t", 1 << 40}, {"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10},
		{"b", 1},
	}
	factor := 1.0
	for _, m := range multipliers {
		if number, found := strings.CutSuffix(value, m.suffix); found {
			value, factor = number, m.factor
			break
		}
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || number < 0 {
		return 0, false
	}
	return int64(number * factor), true
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	value, exp := float64(n), 0
	for value >= unit && exp < 5 {
		value /= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", value, "KMGTP"[exp-1])
}
