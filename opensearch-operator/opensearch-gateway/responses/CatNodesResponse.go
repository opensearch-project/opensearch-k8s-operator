package responses

type CatNodesResponse struct {
	Ip             string `json:"ip"`
	HeapPercent    string `json:"heap.percent"`
	RamPercent     string `json:"ram.percent"`
	Cpu            string `json:"cpu"`
	Load1m         string `json:"load_1m"`
	Load5m         string `json:"load_5m"`
	Load15m        string `json:"load_15m"`
	NodeRole       string `json:"node.role"`
	Master         string `json:"master"`
	ClusterManager string `json:"cluster_manager"`
	Name           string `json:"name"`
}

// ElectedClusterManager is true when this row is the elected cluster manager.
// 1.x JSON uses "master". 2.x and 3.x use "cluster_manager".
func (n CatNodesResponse) ElectedClusterManager() bool {
	return n.Master == "*" || n.ClusterManager == "*"
}
