package monitor

import "time"

// DiskMount represents a real (non-virtual) filesystem mount snapshot parsed from df -B1 -P -T.
type DiskMount struct {
	Device      string  `json:"device"`
	MountPoint  string  `json:"mount_point"`
	FSType      string  `json:"fs_type"`
	UsedBytes   int64   `json:"used_bytes"`
	TotalBytes  int64   `json:"total_bytes"`
	AvailBytes  int64   `json:"avail_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

// MetricSample represents a single point-in-time host resource sample aligned with metric_samples.
type MetricSample struct {
	ID               int64       `json:"id"`
	ServerID         string      `json:"server_id"`
	CollectedAt      string      `json:"collected_at"`
	CPUPercent       float64     `json:"cpu_percent"`
	Load1            float64     `json:"load_1"`
	Load5            float64     `json:"load_5"`
	Load15           float64     `json:"load_15"`
	MemUsedBytes     int64       `json:"mem_used_bytes"`
	MemTotalBytes    int64       `json:"mem_total_bytes"`
	DiskUsedBytes    int64       `json:"disk_used_bytes"`
	DiskTotalBytes   int64       `json:"disk_total_bytes"`
	Disks            []DiskMount `json:"disks"`
	NetRxBytesPerSec float64     `json:"net_rx_bytes_per_sec"`
	NetTxBytesPerSec float64     `json:"net_tx_bytes_per_sec"`
	UptimeSec        int64       `json:"uptime_sec"`
}

// CPUSnapshot stores cumulative aggregate CPU ticks from /proc/stat.
type CPUSnapshot struct {
	Total uint64
	Idle  uint64
}

// NetSnapshot stores cumulative non-loopback network byte counters from /proc/net/dev.
type NetSnapshot struct {
	RxBytes    uint64
	TxBytes    uint64
	CapturedAt time.Time
}

// RawProbeSnapshot holds the parsed raw readings from a single remote Linux metric probe execution.
type RawProbeSnapshot struct {
	CPU1           CPUSnapshot
	CPU2           *CPUSnapshot
	Load1          float64
	Load5          float64
	Load15         float64
	MemUsedBytes   int64
	MemTotalBytes  int64
	DiskUsedBytes  int64
	DiskTotalBytes int64
	Disks          []DiskMount
	NetTotalRx     uint64
	NetTotalTx     uint64
	UptimeSec      int64
}
