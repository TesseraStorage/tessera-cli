package hosts

type AggregatedHostStats struct {
	Active        uint64 `json:"active"`
	GoodForUpload uint64 `json:"goodForUpload"`
	TotalScans    int64  `json:"totalScans"`
	FailedScans   int64  `json:"failedScans"`
}

func (m *HostManager) AggregatedHostStats() (AggregatedHostStats, error) {
	return m.store.AggregatedHostStats()
}
