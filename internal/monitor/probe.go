package monitor

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/clock"
)

const (
	sectionStat1   = "===SP_STAT_1==="
	sectionStat2   = "===SP_STAT_2==="
	sectionLoadAvg = "===SP_LOADAVG==="
	sectionMemInfo = "===SP_MEMINFO==="
	sectionDF      = "===SP_DF==="
	sectionNetDev  = "===SP_NET_DEV==="
	sectionUptime  = "===SP_UPTIME==="

	kibBytes = int64(1024)
)

// BuildMetricCommand constructs a single-shot non-interactive POSIX shell script
// that reads native Linux /proc files and df -B1 -P -T without third-party tools.
// When withInitialCPUSample is true, /proc/stat is sampled twice across a short
// POSIX-compatible sleep interval so the very first sample can compute CPU usage.
func BuildMetricCommand(withInitialCPUSample bool) string {
	lines := []string{
		`printf '%s\n' '` + sectionStat1 + `'`,
		`head -n 1 /proc/stat 2>/dev/null || true`,
	}
	if withInitialCPUSample {
		lines = append(lines,
			`sleep 0.2 2>/dev/null || sleep 1`,
			`printf '%s\n' '`+sectionStat2+`'`,
			`head -n 1 /proc/stat 2>/dev/null || true`,
		)
	}
	lines = append(lines,
		`printf '%s\n' '`+sectionLoadAvg+`'`,
		`cat /proc/loadavg 2>/dev/null || true`,
		`printf '%s\n' '`+sectionMemInfo+`'`,
		`cat /proc/meminfo 2>/dev/null || true`,
		`printf '%s\n' '`+sectionDF+`'`,
		`LC_ALL=C df -B1 -P -T 2>/dev/null || true`,
		`printf '%s\n' '`+sectionNetDev+`'`,
		`cat /proc/net/dev 2>/dev/null || true`,
		`printf '%s\n' '`+sectionUptime+`'`,
		`cat /proc/uptime 2>/dev/null || true`,
	)
	return strings.Join(lines, "\n")
}

// ParseMetricOutput parses sectioned stdout emitted by BuildMetricCommand into a RawProbeSnapshot.
// Required sections (/proc/stat, /proc/loadavg, /proc/meminfo, /proc/uptime) must be present and valid.
func ParseMetricOutput(stdout string) (RawProbeSnapshot, error) {
	sections := splitSections(stdout)

	stat1Lines, ok := sections[sectionStat1]
	if !ok {
		return RawProbeSnapshot{}, errors.New("missing /proc/stat section in metric output")
	}
	cpu1, err := parseCPUStat(stat1Lines)
	if err != nil {
		return RawProbeSnapshot{}, fmt.Errorf("parse /proc/stat: %w", err)
	}

	var cpu2 *CPUSnapshot
	if stat2Lines, hasStat2 := sections[sectionStat2]; hasStat2 {
		snap, err := parseCPUStat(stat2Lines)
		if err != nil {
			return RawProbeSnapshot{}, fmt.Errorf("parse second /proc/stat sample: %w", err)
		}
		cpu2 = &snap
	}

	loadLines, ok := sections[sectionLoadAvg]
	if !ok {
		return RawProbeSnapshot{}, errors.New("missing /proc/loadavg section in metric output")
	}
	load1, load5, load15, err := parseLoadAvg(loadLines)
	if err != nil {
		return RawProbeSnapshot{}, fmt.Errorf("parse /proc/loadavg: %w", err)
	}

	memLines, ok := sections[sectionMemInfo]
	if !ok {
		return RawProbeSnapshot{}, errors.New("missing /proc/meminfo section in metric output")
	}
	memUsed, memTotal, err := parseMemInfo(memLines)
	if err != nil {
		return RawProbeSnapshot{}, fmt.Errorf("parse /proc/meminfo: %w", err)
	}

	uptimeLines, ok := sections[sectionUptime]
	if !ok {
		return RawProbeSnapshot{}, errors.New("missing /proc/uptime section in metric output")
	}
	uptimeSec, err := parseUptime(uptimeLines)
	if err != nil {
		return RawProbeSnapshot{}, fmt.Errorf("parse /proc/uptime: %w", err)
	}

	disks, rootDiskUsed, rootDiskTotal := parseDF(sections[sectionDF])
	netRx, netTx := parseNetDev(sections[sectionNetDev])

	return RawProbeSnapshot{
		CPU1:           cpu1,
		CPU2:           cpu2,
		Load1:          load1,
		Load5:          load5,
		Load15:         load15,
		MemUsedBytes:   memUsed,
		MemTotalBytes:  memTotal,
		DiskUsedBytes:  rootDiskUsed,
		DiskTotalBytes: rootDiskTotal,
		Disks:          disks,
		NetTotalRx:     netRx,
		NetTotalTx:     netTx,
		UptimeSec:      uptimeSec,
	}, nil
}

// ComputeSample derives a MetricSample and updated CPU/network baseline snapshots
// from raw probe readings and optional previous snapshots.
func ComputeSample(
	serverID string,
	collectedAt time.Time,
	raw RawProbeSnapshot,
	prevCPU *CPUSnapshot,
	prevNet *NetSnapshot,
) (MetricSample, CPUSnapshot, NetSnapshot) {
	curCPU := raw.CPU1
	if raw.CPU2 != nil {
		curCPU = *raw.CPU2
	}

	var cpuPercent float64
	if prevCPU != nil {
		cpuPercent = computeCPUPercent(*prevCPU, curCPU)
	} else if raw.CPU2 != nil {
		cpuPercent = computeCPUPercent(raw.CPU1, *raw.CPU2)
	}

	var netRxPerSec, netTxPerSec float64
	if prevNet != nil {
		elapsed := collectedAt.Sub(prevNet.CapturedAt).Seconds()
		if elapsed > 0 {
			if raw.NetTotalRx >= prevNet.RxBytes {
				netRxPerSec = computeRate(raw.NetTotalRx-prevNet.RxBytes, elapsed)
			}
			if raw.NetTotalTx >= prevNet.TxBytes {
				netTxPerSec = computeRate(raw.NetTotalTx-prevNet.TxBytes, elapsed)
			}
		}
	}

	disks := make([]DiskMount, len(raw.Disks))
	copy(disks, raw.Disks)

	sample := MetricSample{
		ServerID:         serverID,
		CollectedAt:      clock.FormatRFC3339(collectedAt),
		CPUPercent:       cpuPercent,
		Load1:            round2(clampNonNegative(raw.Load1)),
		Load5:            round2(clampNonNegative(raw.Load5)),
		Load15:           round2(clampNonNegative(raw.Load15)),
		MemUsedBytes:     raw.MemUsedBytes,
		MemTotalBytes:    raw.MemTotalBytes,
		DiskUsedBytes:    raw.DiskUsedBytes,
		DiskTotalBytes:   raw.DiskTotalBytes,
		Disks:            disks,
		NetRxBytesPerSec: netRxPerSec,
		NetTxBytesPerSec: netTxPerSec,
		UptimeSec:        raw.UptimeSec,
	}

	nextNet := NetSnapshot{
		RxBytes:    raw.NetTotalRx,
		TxBytes:    raw.NetTotalTx,
		CapturedAt: collectedAt,
	}

	return sample, curCPU, nextNet
}

func isKnownSection(marker string) bool {
	switch marker {
	case sectionStat1, sectionStat2, sectionLoadAvg, sectionMemInfo, sectionDF, sectionNetDev, sectionUptime:
		return true
	default:
		return false
	}
}

func splitSections(stdout string) map[string][]string {
	sections := make(map[string][]string)
	normalized := strings.ReplaceAll(stdout, "\r\n", "\n")
	current := ""
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if isKnownSection(trimmed) {
			current = trimmed
			sections[current] = []string{}
			continue
		}
		if strings.HasPrefix(trimmed, "===SP_") && strings.HasSuffix(trimmed, "===") {
			current = ""
			continue
		}
		if current != "" {
			sections[current] = append(sections[current], line)
		}
	}
	return sections
}

func parseCPUStat(lines []string) (CPUSnapshot, error) {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "cpu" {
			continue
		}
		numFields := fields[1:]
		if len(numFields) < 4 {
			return CPUSnapshot{}, fmt.Errorf("aggregate cpu line has %d numeric columns, want at least 4", len(numFields))
		}
		// Sum at most the first 8 columns (user, nice, system, idle, iowait, irq, softirq, steal).
		// Columns 9+ (guest, guest_nice) are already accounted in user/nice by the Linux kernel.
		limit := len(numFields)
		if limit > 8 {
			limit = 8
		}
		var (
			total uint64
			idle  uint64
		)
		for i := 0; i < limit; i++ {
			v, err := strconv.ParseUint(numFields[i], 10, 64)
			if err != nil {
				return CPUSnapshot{}, fmt.Errorf("invalid cpu tick column %d (%q): %w", i+1, numFields[i], err)
			}
			if v > math.MaxUint64-total {
				return CPUSnapshot{}, errors.New("cpu tick sum overflow")
			}
			total += v
			if i == 3 || i == 4 {
				idle += v
			}
		}
		return CPUSnapshot{Total: total, Idle: idle}, nil
	}
	return CPUSnapshot{}, errors.New("missing aggregate cpu line")
}

func parseLoadAvg(lines []string) (float64, float64, float64, error) {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 3 {
			return 0, 0, 0, fmt.Errorf("loadavg line has %d fields, want at least 3", len(fields))
		}
		var vals [3]float64
		for i := 0; i < 3; i++ {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return 0, 0, 0, fmt.Errorf("invalid loadavg field %d (%q)", i+1, fields[i])
			}
			vals[i] = v
		}
		return vals[0], vals[1], vals[2], nil
	}
	return 0, 0, 0, errors.New("empty section")
}

func parseMemInfo(lines []string) (usedBytes, totalBytes int64, err error) {
	var (
		memTotalKiB     int64
		memAvailableKiB int64
		memFreeKiB      int64
		buffersKiB      int64
		cachedKiB       int64
		hasMemTotal     bool
		hasMemAvailable bool
		hasMemFree      bool
	)

	parseKiB := func(key, rest string) (int64, error) {
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, fmt.Errorf("missing value for %s", key)
		}
		v, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || v < 0 || v > math.MaxInt64/kibBytes {
			return 0, fmt.Errorf("invalid value for %s (%q)", key, fields[0])
		}
		return v, nil
	}

	for _, line := range lines {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		switch key {
		case "MemTotal":
			v, err := parseKiB(key, rest)
			if err != nil {
				return 0, 0, err
			}
			memTotalKiB = v
			hasMemTotal = true
		case "MemAvailable":
			v, err := parseKiB(key, rest)
			if err != nil {
				return 0, 0, err
			}
			memAvailableKiB = v
			hasMemAvailable = true
		case "MemFree":
			v, err := parseKiB(key, rest)
			if err != nil {
				return 0, 0, err
			}
			memFreeKiB = v
			hasMemFree = true
		case "Buffers":
			v, err := parseKiB(key, rest)
			if err != nil {
				return 0, 0, err
			}
			buffersKiB = v
		case "Cached":
			v, err := parseKiB(key, rest)
			if err != nil {
				return 0, 0, err
			}
			cachedKiB = v
		}
	}

	if !hasMemTotal {
		return 0, 0, errors.New("missing MemTotal")
	}
	if memTotalKiB <= 0 {
		return 0, 0, errors.New("MemTotal must be positive")
	}

	var usedKiB int64
	if hasMemAvailable {
		usedKiB = memTotalKiB - memAvailableKiB
	} else if hasMemFree {
		usedKiB = memTotalKiB - memFreeKiB - buffersKiB - cachedKiB
	} else {
		return 0, 0, errors.New("missing MemAvailable and MemFree")
	}

	if usedKiB < 0 {
		usedKiB = 0
	} else if usedKiB > memTotalKiB {
		usedKiB = memTotalKiB
	}

	return usedKiB * kibBytes, memTotalKiB * kibBytes, nil
}

func parseDF(lines []string) (disks []DiskMount, rootUsed, rootTotal int64) {
	disks = make([]DiskMount, 0)
	foundRoot := false

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		cols, mountPoint, ok := splitDFFields(line)
		if !ok {
			continue
		}
		if strings.EqualFold(cols[0], "Filesystem") {
			continue
		}
		if isVirtualFSType(cols[1]) {
			continue
		}

		totalBytes, errTotal := strconv.ParseInt(cols[2], 10, 64)
		usedBytes, errUsed := strconv.ParseInt(cols[3], 10, 64)
		availBytes, errAvail := strconv.ParseInt(cols[4], 10, 64)
		if errTotal != nil || errUsed != nil || errAvail != nil ||
			totalBytes < 0 || usedBytes < 0 {
			continue
		}
		if availBytes < 0 {
			availBytes = 0
		}

		var usedPercent float64
		if totalBytes > 0 {
			usedPercent = round2(clamp(float64(usedBytes)/float64(totalBytes)*100, 0, 100))
		}

		mount := DiskMount{
			Device:      cols[0],
			MountPoint:  mountPoint,
			FSType:      cols[1],
			UsedBytes:   usedBytes,
			TotalBytes:  totalBytes,
			AvailBytes:  availBytes,
			UsedPercent: usedPercent,
		}
		disks = append(disks, mount)

		// Select the first valid root "/" mount (preferring a non-zero total if an earlier
		// entry such as a dummy rootfs reported 0) and never sum duplicate "/" entries.
		if mountPoint == "/" && (!foundRoot || (rootTotal == 0 && totalBytes > 0)) {
			rootUsed = usedBytes
			rootTotal = totalBytes
			foundRoot = true
		}
	}

	return disks, rootUsed, rootTotal
}

// splitDFFields extracts the first 6 whitespace-delimited columns of a `df -B1 -P -T`
// output line and preserves the remainder after the separator whitespace verbatim as
// mountPoint so single and consecutive spaces in mount paths are not lost.
func splitDFFields(line string) ([6]string, string, bool) {
	var cols [6]string
	i := 0
	n := len(line)
	for col := 0; col < 6; col++ {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return cols, "", false
		}
		start := i
		for i < n && line[i] != ' ' && line[i] != '\t' {
			i++
		}
		cols[col] = line[start:i]
	}

	if i >= n || (line[i] != ' ' && line[i] != '\t') {
		return cols, "", false
	}
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return cols, "", false
	}

	mountPoint := strings.TrimRight(line[i:], "\r")
	if mountPoint == "" {
		return cols, "", false
	}
	return cols, mountPoint, true
}

func isVirtualFSType(fsType string) bool {
	ft := strings.ToLower(strings.TrimSpace(fsType))
	switch ft {
	case "tmpfs", "devtmpfs", "overlay", "squashfs", "proc", "sysfs", "ramfs":
		return true
	}
	return strings.HasPrefix(ft, "cgroup")
}

func parseNetDev(lines []string) (totalRx, totalTx uint64) {
	for _, line := range lines {
		idx := strings.LastIndexByte(line, ':')
		if idx < 0 {
			continue
		}
		iface := strings.TrimSpace(line[:idx])
		if iface == "" || iface == "lo" {
			continue
		}
		fields := strings.Fields(line[idx+1:])
		if len(fields) < 9 {
			continue
		}
		rx, errRx := strconv.ParseUint(fields[0], 10, 64)
		tx, errTx := strconv.ParseUint(fields[8], 10, 64)
		if errRx != nil || errTx != nil {
			continue
		}
		totalRx += rx
		totalTx += tx
	}
	return totalRx, totalTx
}

func parseUptime(lines []string) (int64, error) {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		val, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("invalid uptime value %q", fields[0])
		}
		return int64(val), nil
	}
	return 0, errors.New("empty section")
}

func computeCPUPercent(prev, cur CPUSnapshot) float64 {
	if cur.Total <= prev.Total {
		return 0
	}
	totalDelta := cur.Total - prev.Total
	var idleDelta uint64
	if cur.Idle > prev.Idle {
		idleDelta = cur.Idle - prev.Idle
	}
	if idleDelta >= totalDelta {
		return 0
	}
	busy := totalDelta - idleDelta
	pct := float64(busy) / float64(totalDelta) * 100
	return round2(clamp(pct, 0, 100))
}

func computeRate(delta uint64, elapsedSec float64) float64 {
	if elapsedSec <= 0 {
		return 0
	}
	rate := float64(delta) / elapsedSec
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
		return 0
	}
	return round2(rate)
}

func clampNonNegative(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func clamp(v, minVal, maxVal float64) float64 {
	if math.IsNaN(v) {
		return minVal
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func round2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	scaled := v * 100
	if math.IsInf(scaled, 0) {
		return v
	}
	r := math.Round(scaled) / 100
	if r == 0 {
		return 0
	}
	return r
}
