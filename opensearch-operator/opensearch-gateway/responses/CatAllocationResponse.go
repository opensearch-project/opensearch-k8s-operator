package responses

// CatAllocationResponse is one row of _cat/allocation?bytes=b. Shards that are
// not assigned show up in a row whose node is "UNASSIGNED".
type CatAllocationResponse struct {
	Shards      string `json:"shards"`
	DiskIndices string `json:"disk.indices"`
	DiskUsed    string `json:"disk.used"`
	DiskAvail   string `json:"disk.avail"`
	DiskTotal   string `json:"disk.total"`
	DiskPercent string `json:"disk.percent"`
	Host        string `json:"host"`
	Ip          string `json:"ip"`
	Node        string `json:"node"`
}
