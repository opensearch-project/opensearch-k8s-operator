package services

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/jarcoal/httpmock"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/opensearch-gateway/responses"
)

func TestLastCopyOnNode(t *testing.T) {
	sh := func(idx, s, pr, state, node string) responses.CatShardsResponse {
		return responses.CatShardsResponse{Index: idx, Shard: s, PrimaryOrReplica: pr, State: state, NodeName: node}
	}
	tests := []struct {
		name   string
		shards []responses.CatShardsResponse
		want   bool
	}{
		{"replica started elsewhere", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n0"), sh("a", "0", "r", "STARTED", "n1")}, false},
		{"primary with unassigned replica", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n0"), sh("a", "0", "r", "UNASSIGNED", "")}, true},
		// Unlike a restart, a removed node does not come back with its data.
		{"zero replicas", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n0")}, true},
		{"only copy elsewhere is initializing", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n0"), sh("a", "0", "r", "INITIALIZING", "n1")}, true},
		{"relocating away from the node", []responses.CatShardsResponse{sh("a", "0", "p", "RELOCATING", "n0 -> 10.0.0.2 id n2")}, true},
		{"search replica elsewhere is not a copy", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n0"), sh("a", "0", "s", "STARTED", "n1")}, true},
		{"search replica on the node is not needed", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n1"), sh("a", "0", "s", "STARTED", "n0")}, false},
		{"nothing on the node", []responses.CatShardsResponse{sh("a", "0", "p", "STARTED", "n1")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, got := lastCopyOnNode(tt.shards, "n0"); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRemainingDataNodes(t *testing.T) {
	nodes := []responses.CatNodesResponse{
		{Name: "data-0", NodeRole: "dimr"},
		{Name: "data-1", NodeRole: "di"},
		{Name: "data-2", NodeRole: "di"},
		{Name: "master-0", NodeRole: "m"},
		{Name: "warm-0", NodeRole: "w"},
	}
	got := remainingDataNodes(nodes, "data-2")
	if strings.Join(got, ",") != "data-0,data-1" {
		t.Errorf("data node: got %v", got)
	}
	got = remainingDataNodes(nodes, "warm-0")
	if len(got) != 0 {
		t.Errorf("warm node: got %v, want none", got)
	}
}

func TestReplicaBlocker(t *testing.T) {
	tests := []struct {
		name      string
		settings  map[string]string
		remaining int
		blocked   bool
	}{
		{"one replica, two nodes left", map[string]string{settingNumberOfReplicas: "1"}, 2, false},
		{"two replicas, two nodes left", map[string]string{settingNumberOfReplicas: "2"}, 2, true},
		{"number_of_replicas missing defaults to one", map[string]string{}, 1, true},
		{"auto expand uses the lower bound", map[string]string{settingNumberOfReplicas: "4", settingAutoExpandReplicas: "0-all"}, 1, false},
		{"auto expand lower bound too high", map[string]string{settingAutoExpandReplicas: "2-5"}, 2, true},
		{"auto expand disabled", map[string]string{settingNumberOfReplicas: "2", settingAutoExpandReplicas: "false"}, 2, true},
		{"unreadable value is ignored", map[string]string{settingNumberOfReplicas: "many"}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replicaBlocker([]string{"idx"}, map[string]map[string]string{"idx": tt.settings}, tt.remaining)
			if (got != nil) != tt.blocked {
				t.Errorf("got %v, want blocked=%v", got, tt.blocked)
			}
		})
	}
}

func TestAllocationFilterBlocker(t *testing.T) {
	remaining := []string{"data-0", "data-1"}
	tests := []struct {
		name            string
		indexSettings   map[string]string
		clusterSettings map[string]string
		blocked         bool
	}{
		{"no filters", nil, nil, false},
		{"index pinned to the leaving node", map[string]string{"index.routing.allocation.require._name": "data-2"}, nil, true},
		{"index include lists a remaining node", map[string]string{"index.routing.allocation.include._name": "data-2,data-1"}, nil, false},
		{"wildcard matches a remaining node", map[string]string{"index.routing.allocation.require._name": "data-*"}, nil, false},
		{"cluster-wide filter on the leaving node", nil, map[string]string{"cluster.routing.allocation.include._name": "data-2"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := allocationFilterBlocker([]string{"idx"}, map[string]map[string]string{"idx": tt.indexSettings}, tt.clusterSettings, remaining)
			if (got != nil) != tt.blocked {
				t.Errorf("got %v, want blocked=%v", got, tt.blocked)
			}
		})
	}
}

func TestDiskBlocker(t *testing.T) {
	const gb = 1 << 30
	row := func(node string, indices, used, avail, total int64) responses.CatAllocationResponse {
		itoa := func(n int64) string { return strconv.FormatInt(n, 10) }
		return responses.CatAllocationResponse{Node: node, DiskIndices: itoa(indices), DiskUsed: itoa(used), DiskAvail: itoa(avail), DiskTotal: itoa(total)}
	}
	// data-2 leaves with 30gb of shards. data-0 and data-1 have 100gb disks with 70gb used.
	allocation := []responses.CatAllocationResponse{
		row("data-0", 60*gb, 70*gb, 30*gb, 100*gb),
		row("data-1", 60*gb, 70*gb, 30*gb, 100*gb),
		row("data-2", 30*gb, 40*gb, 60*gb, 100*gb),
		{Node: unassignedAllocationNode, Shards: "3"},
	}
	remaining := []string{"data-0", "data-1"}
	tests := []struct {
		name     string
		settings map[string]string
		blocked  bool
	}{
		{"default 90% leaves 40gb of room", nil, false},
		{"80% leaves 20gb of room", map[string]string{settingHighWatermark: "80%"}, true},
		{"ratio form", map[string]string{settingHighWatermark: "0.8"}, true},
		{"free space form", map[string]string{settingHighWatermark: "10gb"}, false},
		{"free space form too tight", map[string]string{settingHighWatermark: "25gb"}, true},
		{"threshold disabled", map[string]string{settingHighWatermark: "80%", settingDiskThreshold: "false"}, false},
		{"unreadable watermark", map[string]string{settingHighWatermark: "lots"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := diskBlocker("data-2", remaining, allocation, tt.settings)
			if (got != nil) != tt.blocked {
				t.Errorf("got %v, want blocked=%v", got, tt.blocked)
			}
		})
	}
}

func TestDiskBlockerReasonIsStable(t *testing.T) {
	allocation := func(used string) []responses.CatAllocationResponse {
		return []responses.CatAllocationResponse{
			{Node: "data-0", DiskIndices: "0", DiskUsed: used, DiskAvail: "10", DiskTotal: "100"},
			{Node: "data-1", DiskIndices: "50", DiskUsed: "50", DiskAvail: "50", DiskTotal: "100"},
		}
	}
	first := diskBlocker("data-1", []string{"data-0"}, allocation("85"), nil)
	second := diskBlocker("data-1", []string{"data-0"}, allocation("88"), nil)
	if first == nil || second == nil {
		t.Fatalf("expected both to block, got %v and %v", first, second)
	}
	if first.Reason != second.Reason {
		t.Errorf("reason changed with disk usage: %q vs %q", first.Reason, second.Reason)
	}
	if first.Details == second.Details {
		t.Errorf("details should carry the current figures, both are %q", first.Details)
	}
}

func TestParseByteSize(t *testing.T) {
	tests := map[string]int64{
		"1024":  1024,
		"300mb": 300 << 20,
		"1.5g":  3 << 29,
		"2TB":   2 << 40,
		"10b":   10,
	}
	for in, want := range tests {
		if got, ok := parseByteSize(in); !ok || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	if _, ok := parseByteSize("-1mb"); ok {
		t.Error("negative size accepted")
	}
}

func TestFirstNoDecision(t *testing.T) {
	explain := responses.AllocationExplainResponse{
		Index: "logs",
		Shard: 3,
		NodeAllocationDecisions: []responses.AllocationExplainNodeDecision{
			{Name: "data-0", Deciders: []responses.AllocationDecision{{Decider: "max_retry", Decision: "YES"}}},
			{Name: "data-1", Deciders: []responses.AllocationDecision{{Decider: "disk_threshold", Decision: "NO", Explanation: "the node is above the high watermark"}}},
		},
	}
	want := "logs[3] cannot move to data-1: [disk_threshold] the node is above the high watermark"
	if got := firstNoDecision(explain); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := firstNoDecision(responses.AllocationExplainResponse{}); got != "" {
		t.Errorf("no decisions: got %q", got)
	}
}

func TestCheckDrainFeasible(t *testing.T) {
	tr := httpmock.NewMockTransport()
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		tr.RegisterResponder(m, `=~^http://os.test:9200/?$`, httpmock.NewStringResponder(200, `{"version":{"number":"2.0.0"}}`))
	}
	tr.RegisterResponder(http.MethodGet, `=~/_cat/shards`, httpmock.NewStringResponder(200,
		`[{"index":"logs","shard":"0","prirep":"p","state":"STARTED","node":"data-2"},
		  {"index":"logs","shard":"0","prirep":"r","state":"STARTED","node":"data-0"}]`))
	tr.RegisterResponder(http.MethodGet, `=~/_cat/nodes`, httpmock.NewStringResponder(200,
		`[{"name":"data-0","node.role":"di"},{"name":"data-1","node.role":"di"},{"name":"data-2","node.role":"di"}]`))
	tr.RegisterResponder(http.MethodGet, `=~/_cluster/settings`, httpmock.NewStringResponder(200,
		`{"persistent":{},"transient":{},"defaults":{"cluster.routing.allocation.disk.watermark.high":"90%"}}`))
	var settingsPath string
	tr.RegisterResponder(http.MethodGet, `=~/_all/_settings/`, func(r *http.Request) (*http.Response, error) {
		settingsPath = r.URL.Path
		return httpmock.NewStringResponse(200,
			`{"logs":{"settings":{"index.number_of_replicas":"1","index.routing.allocation.require._name":"data-2"}}}`), nil
	})
	tr.RegisterNoResponder(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		return httpmock.NewStringResponse(404, ""), nil
	})
	c, err := NewOsClusterClient("http://os.test:9200", "u", "p", WithTransport(tr))
	if err != nil {
		t.Fatal(err)
	}

	blocker, err := CheckDrainFeasible(context.Background(), c, "data-2")
	if err != nil {
		t.Fatal(err)
	}
	if blocker == nil || !strings.Contains(blocker.Reason, "index.routing.allocation.require._name") {
		t.Fatalf("expected the allocation filter to block, got %v", blocker)
	}
	if !strings.Contains(settingsPath, "index.number_of_replicas,index.auto_expand_replicas") {
		t.Errorf("index settings requested as %q", settingsPath)
	}
}

func TestCheckDrainFeasibleEmptyNode(t *testing.T) {
	tr := httpmock.NewMockTransport()
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		tr.RegisterResponder(m, `=~^http://os.test:9200/?$`, httpmock.NewStringResponder(200, `{"version":{"number":"2.0.0"}}`))
	}
	tr.RegisterResponder(http.MethodGet, `=~/_cat/shards`, httpmock.NewStringResponder(200,
		`[{"index":"logs","shard":"0","prirep":"p","state":"STARTED","node":"data-0"}]`))
	tr.RegisterNoResponder(func(r *http.Request) (*http.Response, error) {
		t.Errorf("an empty node needs no further checks, got %s %s", r.Method, r.URL)
		return httpmock.NewStringResponse(404, ""), nil
	})
	c, err := NewOsClusterClient("http://os.test:9200", "u", "p", WithTransport(tr))
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := CheckDrainFeasible(context.Background(), c, "data-2")
	if err != nil || blocker != nil {
		t.Errorf("got %v, %v; want nothing", blocker, err)
	}
}
