package monitor_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/kongshan4219/stackpier/internal/monitor"
)

func TestBuildMetricCommand(t *testing.T) {
	t.Parallel()

	requiredCommon := []string{
		"===SP_STAT_1===",
		"===SP_LOADAVG===",
		"===SP_MEMINFO===",
		"===SP_DF===",
		"===SP_NET_DEV===",
		"===SP_UPTIME===",
		"/proc/stat",
		"/proc/loadavg",
		"/proc/meminfo",
		"df -B1 -P -T",
		"/proc/net/dev",
		"/proc/uptime",
	}

	t.Run("with initial CPU sample", func(t *testing.T) {
		t.Parallel()
		cmd := monitor.BuildMetricCommand(true)
		for _, want := range requiredCommon {
			if !strings.Contains(cmd, want) {
				t.Errorf("BuildMetricCommand(true) missing %q\ncommand:\n%s", want, cmd)
			}
		}
		if !strings.Contains(cmd, "===SP_STAT_2===") {
			t.Errorf("BuildMetricCommand(true) missing ===SP_STAT_2===\ncommand:\n%s", cmd)
		}
		if !strings.Contains(cmd, "sleep 0.2 2>/dev/null || sleep 1") {
			t.Errorf("BuildMetricCommand(true) missing POSIX-safe sleep fallback\ncommand:\n%s", cmd)
		}
		if strings.Index(cmd, "===SP_STAT_1===") >= strings.Index(cmd, "===SP_STAT_2===") {
			t.Errorf("BuildMetricCommand(true) should emit ===SP_STAT_1=== before ===SP_STAT_2===")
		}
	})

	t.Run("without initial CPU sample", func(t *testing.T) {
		t.Parallel()
		cmd := monitor.BuildMetricCommand(false)
		for _, want := range requiredCommon {
			if !strings.Contains(cmd, want) {
				t.Errorf("BuildMetricCommand(false) missing %q\ncommand:\n%s", want, cmd)
			}
		}
		if strings.Contains(cmd, "===SP_STAT_2===") {
			t.Errorf("BuildMetricCommand(false) must not contain ===SP_STAT_2===\ncommand:\n%s", cmd)
		}
		if strings.Contains(cmd, "sleep") {
			t.Errorf("BuildMetricCommand(false) must not contain sleep\ncommand:\n%s", cmd)
		}
	})
}

func TestParseMetricOutput_FullLinuxOutputAndVirtualFSFilter(t *testing.T) {
	t.Parallel()

	stdout := strings.Join([]string{
		"Welcome to Ubuntu 24.04 LTS",
		"===SP_STAT_1===",
		"cpu  1000 50 300 4000 100 20 30 10 999 888",
		"cpu0 500 25 150 2000 50 10 15 5 0 0",
		"===SP_STAT_2===",
		"cpu  1100 55 345 4040 110 20 30 10 999 888",
		"===SP_LOADAVG===",
		"0.42 0.55 0.61 2/318 14291",
		"===SP_MEMINFO===",
		"MemTotal:       16384000 kB",
		"MemFree:         2048000 kB",
		"MemAvailable:    8192000 kB",
		"Buffers:          512000 kB",
		"Cached:          4096000 kB",
		"===SP_DF===",
		"Filesystem     Type     1-blocks        Used    Available Capacity Mounted on",
		"udev           devtmpfs 8212426752         0   8212426752       0% /dev",
		"tmpfs          tmpfs    1651806208   1466368   1650339840       1% /run",
		"/dev/sda1      ext4    50000000000 20000000000 27500000000      43% /",
		"/dev/sdb1      xfs    100000000000 25000000000 75000000000      25% /data",
		"/dev/sdc1      ext4   300000000000 100000000000 200000000000    34% /mnt/backup drive",
		"overlay        overlay 50000000000 20000000000 27500000000      43% /var/lib/docker/overlay2/abc/merged",
		"/dev/loop0     squashfs   66977792  66977792            0     100% /snap/core20/1234",
		"proc           proc              0         0            0        - /proc",
		"sysfs          sysfs             0         0            0        - /sys",
		"cgroup         cgroup            0         0            0        - /sys/fs/cgroup/systemd",
		"cgroup2        cgroup2           0         0            0        - /sys/fs/cgroup",
		"ramfs          ramfs             0         0            0        - /mnt/ram",
		"===SP_NET_DEV===",
		"Inter-|   Receive                                                |  Transmit",
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed",
		"    lo: 99999999  12345    0    0    0     0          0         0 88888888  12345    0    0    0     0       0          0",
		"  eth0:1234567890  50000    0    0    0     0          0         0 456789012  40000    0    0    0     0       0          0",
		"  eth1:   1000000   1000    0    0    0     0          0         0    500000    500    0    0    0     0       0          0",
		"===SP_UPTIME===",
		"123456.78 234567.89",
	}, "\n")

	got, err := monitor.ParseMetricOutput(stdout)
	if err != nil {
		t.Fatalf("ParseMetricOutput returned unexpected error: %v", err)
	}

	// CPU1: 1000+50+300+4000+100+20+30+10 = 5510 (guest 999 & guest_nice 888 excluded), idle = 4000+100 = 4100
	wantCPU1 := monitor.CPUSnapshot{Total: 5510, Idle: 4100}
	if got.CPU1 != wantCPU1 {
		t.Errorf("CPU1 = %+v, want %+v", got.CPU1, wantCPU1)
	}
	// CPU2: 1100+55+345+4040+110+20+30+10 = 5710, idle = 4040+110 = 4150
	wantCPU2 := monitor.CPUSnapshot{Total: 5710, Idle: 4150}
	if got.CPU2 == nil || *got.CPU2 != wantCPU2 {
		t.Errorf("CPU2 = %+v, want %+v", got.CPU2, wantCPU2)
	}

	if got.Load1 != 0.42 || got.Load5 != 0.55 || got.Load15 != 0.61 {
		t.Errorf("Loads = (%v, %v, %v), want (0.42, 0.55, 0.61)", got.Load1, got.Load5, got.Load15)
	}

	wantMemTotal := int64(16384000) * 1024
	wantMemUsed := int64(16384000-8192000) * 1024
	if got.MemTotalBytes != wantMemTotal || got.MemUsedBytes != wantMemUsed {
		t.Errorf("Mem = (used=%d, total=%d), want (used=%d, total=%d)",
			got.MemUsedBytes, got.MemTotalBytes, wantMemUsed, wantMemTotal)
	}

	if got.DiskUsedBytes != 20000000000 || got.DiskTotalBytes != 50000000000 {
		t.Errorf("Root disk = (used=%d, total=%d), want (20000000000, 50000000000)",
			got.DiskUsedBytes, got.DiskTotalBytes)
	}

	wantDisks := []monitor.DiskMount{
		{
			Device:      "/dev/sda1",
			MountPoint:  "/",
			FSType:      "ext4",
			UsedBytes:   20000000000,
			TotalBytes:  50000000000,
			AvailBytes:  27500000000,
			UsedPercent: 40.0,
		},
		{
			Device:      "/dev/sdb1",
			MountPoint:  "/data",
			FSType:      "xfs",
			UsedBytes:   25000000000,
			TotalBytes:  100000000000,
			AvailBytes:  75000000000,
			UsedPercent: 25.0,
		},
		{
			Device:      "/dev/sdc1",
			MountPoint:  "/mnt/backup drive",
			FSType:      "ext4",
			UsedBytes:   100000000000,
			TotalBytes:  300000000000,
			AvailBytes:  200000000000,
			UsedPercent: 33.33,
		},
	}
	if len(got.Disks) != len(wantDisks) {
		t.Fatalf("len(Disks) = %d, want %d; got = %+v", len(got.Disks), len(wantDisks), got.Disks)
	}
	for i := range wantDisks {
		if got.Disks[i] != wantDisks[i] {
			t.Errorf("Disks[%d] = %+v, want %+v", i, got.Disks[i], wantDisks[i])
		}
	}

	wantRx := uint64(1234567890 + 1000000)
	wantTx := uint64(456789012 + 500000)
	if got.NetTotalRx != wantRx || got.NetTotalTx != wantTx {
		t.Errorf("Net = (rx=%d, tx=%d), want (rx=%d, tx=%d)", got.NetTotalRx, got.NetTotalTx, wantRx, wantTx)
	}

	if got.UptimeSec != 123456 {
		t.Errorf("UptimeSec = %d, want 123456", got.UptimeSec)
	}
}

func TestParseMetricOutput_MeminfoFallbackWithoutMemAvailable(t *testing.T) {
	t.Parallel()

	buildOutput := func(meminfo string) string {
		return strings.Join([]string{
			"===SP_STAT_1===",
			"cpu  10 0 5 85 0 0 0 0",
			"===SP_LOADAVG===",
			"0.10 0.20 0.30 1/100 1000",
			"===SP_MEMINFO===",
			meminfo,
			"===SP_DF===",
			"Filesystem Type 1-blocks Used Available Capacity Mounted on",
			"/dev/vda1 ext4 1000 400 600 40% /",
			"===SP_NET_DEV===",
			"Inter-| Receive | Transmit",
			" face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed",
			"    lo: 100 1 0 0 0 0 0 0 100 1 0 0 0 0 0 0",
			"===SP_UPTIME===",
			"3600.12 7200.34",
		}, "\n")
	}

	t.Run("normal fallback formula", func(t *testing.T) {
		t.Parallel()
		out := buildOutput(strings.Join([]string{
			"MemTotal:        8000000 kB",
			"MemFree:         1000000 kB",
			"Buffers:          500000 kB",
			"Cached:          2500000 kB",
		}, "\n"))

		got, err := monitor.ParseMetricOutput(out)
		if err != nil {
			t.Fatalf("ParseMetricOutput failed: %v", err)
		}
		wantTotal := int64(8000000) * 1024
		wantUsed := int64(8000000-1000000-500000-2500000) * 1024
		if got.MemTotalBytes != wantTotal || got.MemUsedBytes != wantUsed {
			t.Errorf("Mem = (used=%d, total=%d), want (used=%d, total=%d)",
				got.MemUsedBytes, got.MemTotalBytes, wantUsed, wantTotal)
		}
	})

	t.Run("clamps negative fallback result to zero", func(t *testing.T) {
		t.Parallel()
		out := buildOutput(strings.Join([]string{
			"MemTotal:        1000000 kB",
			"MemFree:          500000 kB",
			"Buffers:          300000 kB",
			"Cached:           400000 kB",
		}, "\n"))

		got, err := monitor.ParseMetricOutput(out)
		if err != nil {
			t.Fatalf("ParseMetricOutput failed: %v", err)
		}
		if got.MemTotalBytes != 1000000*1024 {
			t.Errorf("MemTotalBytes = %d, want %d", got.MemTotalBytes, int64(1000000)*1024)
		}
		if got.MemUsedBytes != 0 {
			t.Errorf("MemUsedBytes = %d, want 0 (clamped)", got.MemUsedBytes)
		}
	})

	t.Run("clamps MemAvailable exceeding MemTotal to zero", func(t *testing.T) {
		t.Parallel()
		out := buildOutput(strings.Join([]string{
			"MemTotal:        1000000 kB",
			"MemAvailable:    1200000 kB",
		}, "\n"))

		got, err := monitor.ParseMetricOutput(out)
		if err != nil {
			t.Fatalf("ParseMetricOutput failed: %v", err)
		}
		if got.MemUsedBytes != 0 {
			t.Errorf("MemUsedBytes = %d, want 0 (clamped)", got.MemUsedBytes)
		}
	})
}

func TestComputeSample_CPUInitialAndDeltaAndNetWraparound(t *testing.T) {
	t.Parallel()

	t1 := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC) // 2026-12-01T10:00:00+08:00
	t2 := t1.Add(30 * time.Second)                     // 2026-12-01T10:00:30+08:00

	t.Run("initial sample uses CPU2-CPU1 and zeroes network rate", func(t *testing.T) {
		t.Parallel()
		cpu2 := monitor.CPUSnapshot{Total: 1200, Idle: 850}
		raw := monitor.RawProbeSnapshot{
			CPU1:           monitor.CPUSnapshot{Total: 1000, Idle: 800},
			CPU2:           &cpu2,
			Load1:          1.236,
			Load5:          0.554,
			Load15:         0.1,
			MemUsedBytes:   4096,
			MemTotalBytes:  8192,
			DiskUsedBytes:  1000,
			DiskTotalBytes: 2000,
			Disks:          nil, // verify ComputeSample guarantees non-nil Disks
			NetTotalRx:     50000,
			NetTotalTx:     10000,
			UptimeSec:      900,
		}

		sample, nextCPU, nextNet := monitor.ComputeSample("srv-1", t1, raw, nil, nil)
		if sample.ServerID != "srv-1" {
			t.Errorf("ServerID = %q, want %q", sample.ServerID, "srv-1")
		}
		if sample.CollectedAt != "2026-12-01T10:00:00+08:00" {
			t.Errorf("CollectedAt = %q, want %q", sample.CollectedAt, "2026-12-01T10:00:00+08:00")
		}
		// totalDelta=200, idleDelta=50 -> busy=150 -> 75.0%
		if sample.CPUPercent != 75.0 {
			t.Errorf("CPUPercent = %v, want 75.0", sample.CPUPercent)
		}
		if sample.Load1 != 1.24 || sample.Load5 != 0.55 || sample.Load15 != 0.1 {
			t.Errorf("Loads = (%v, %v, %v), want (1.24, 0.55, 0.1)", sample.Load1, sample.Load5, sample.Load15)
		}
		if sample.NetRxBytesPerSec != 0 || sample.NetTxBytesPerSec != 0 {
			t.Errorf("Initial Net rates = (%v, %v), want (0, 0)", sample.NetRxBytesPerSec, sample.NetTxBytesPerSec)
		}
		if sample.Disks == nil || len(sample.Disks) != 0 {
			t.Errorf("Disks = %#v, want non-nil empty slice", sample.Disks)
		}
		if nextCPU != cpu2 {
			t.Errorf("nextCPU = %+v, want %+v", nextCPU, cpu2)
		}
		if nextNet.RxBytes != 50000 || nextNet.TxBytes != 10000 || !nextNet.CapturedAt.Equal(t1) {
			t.Errorf("nextNet = %+v, want rx=50000 tx=10000 at %v", nextNet, t1)
		}
	})

	t.Run("subsequent sample computes CPU delta and network rate", func(t *testing.T) {
		t.Parallel()
		prevCPU := monitor.CPUSnapshot{Total: 1200, Idle: 850}
		prevNet := monitor.NetSnapshot{RxBytes: 50000, TxBytes: 10000, CapturedAt: t1}
		raw := monitor.RawProbeSnapshot{
			CPU1:       monitor.CPUSnapshot{Total: 1500, Idle: 1050}, // totalDelta=300, idleDelta=200 -> 33.33%
			NetTotalRx: 80000,                                        // +30000 in 30s -> 1000.0 B/s
			NetTotalTx: 16000,                                        // +6000 in 30s -> 200.0 B/s
		}

		sample, nextCPU, nextNet := monitor.ComputeSample("srv-1", t2, raw, &prevCPU, &prevNet)
		if sample.CollectedAt != "2026-12-01T10:00:30+08:00" {
			t.Errorf("CollectedAt = %q, want %q", sample.CollectedAt, "2026-12-01T10:00:30+08:00")
		}
		if sample.CPUPercent != 33.33 {
			t.Errorf("CPUPercent = %v, want 33.33", sample.CPUPercent)
		}
		if sample.NetRxBytesPerSec != 1000.0 || sample.NetTxBytesPerSec != 200.0 {
			t.Errorf("Net rates = (%v, %v), want (1000.0, 200.0)", sample.NetRxBytesPerSec, sample.NetTxBytesPerSec)
		}
		if nextCPU != raw.CPU1 {
			t.Errorf("nextCPU = %+v, want %+v", nextCPU, raw.CPU1)
		}
		if nextNet.RxBytes != 80000 || nextNet.TxBytes != 16000 || !nextNet.CapturedAt.Equal(t2) {
			t.Errorf("nextNet = %+v, want rx=80000 tx=16000 at %v", nextNet, t2)
		}
	})

	t.Run("network counter wraparound and reset safely yield zero", func(t *testing.T) {
		t.Parallel()
		prevCPU := monitor.CPUSnapshot{Total: 2000, Idle: 1500}
		prevNet := monitor.NetSnapshot{RxBytes: 80000, TxBytes: 16000, CapturedAt: t1}
		raw := monitor.RawProbeSnapshot{
			CPU1:       monitor.CPUSnapshot{Total: 500, Idle: 400}, // CPU counter reset after reboot
			NetTotalRx: 1000,                                       // < prev Rx
			NetTotalTx: 500,                                        // < prev Tx
		}

		sample, _, _ := monitor.ComputeSample("srv-1", t2, raw, &prevCPU, &prevNet)
		if sample.CPUPercent != 0 {
			t.Errorf("CPUPercent after counter reset = %v, want 0", sample.CPUPercent)
		}
		if sample.NetRxBytesPerSec != 0 || sample.NetTxBytesPerSec != 0 {
			t.Errorf("Net rates after wraparound = (%v, %v), want (0, 0)", sample.NetRxBytesPerSec, sample.NetTxBytesPerSec)
		}
	})

	t.Run("zero and negative elapsed duration safely yield zero net rate", func(t *testing.T) {
		t.Parallel()
		prevNet := monitor.NetSnapshot{RxBytes: 1000, TxBytes: 1000, CapturedAt: t2}
		raw := monitor.RawProbeSnapshot{
			CPU1:       monitor.CPUSnapshot{Total: 100, Idle: 50},
			NetTotalRx: 5000,
			NetTotalTx: 5000,
		}

		// Zero delta
		sampleZero, _, _ := monitor.ComputeSample("srv-1", t2, raw, nil, &prevNet)
		if sampleZero.NetRxBytesPerSec != 0 || sampleZero.NetTxBytesPerSec != 0 {
			t.Errorf("zero elapsed net rates = (%v, %v), want (0, 0)", sampleZero.NetRxBytesPerSec, sampleZero.NetTxBytesPerSec)
		}
		if sampleZero.CPUPercent != 0 {
			t.Errorf("no baseline CPUPercent = %v, want 0", sampleZero.CPUPercent)
		}

		// Negative delta (clock skew backward)
		sampleNeg, _, _ := monitor.ComputeSample("srv-1", t1, raw, nil, &prevNet)
		if sampleNeg.NetRxBytesPerSec != 0 || sampleNeg.NetTxBytesPerSec != 0 {
			t.Errorf("negative elapsed net rates = (%v, %v), want (0, 0)", sampleNeg.NetRxBytesPerSec, sampleNeg.NetTxBytesPerSec)
		}
	})

	t.Run("asymmetric network wraparound and rate rounding", func(t *testing.T) {
		t.Parallel()
		t3 := t1.Add(3 * time.Second)
		prevNet := monitor.NetSnapshot{RxBytes: 50000, TxBytes: 10000, CapturedAt: t1}
		raw := monitor.RawProbeSnapshot{
			CPU1:       monitor.CPUSnapshot{Total: 100, Idle: 50},
			NetTotalRx: 100,   // wrapped (< 50000) -> 0
			NetTotalTx: 11000, // +1000 in 3s -> 333.33 B/s
		}

		sample, _, _ := monitor.ComputeSample("srv-1", t3, raw, nil, &prevNet)
		if sample.NetRxBytesPerSec != 0 {
			t.Errorf("wrapped NetRxBytesPerSec = %v, want 0", sample.NetRxBytesPerSec)
		}
		if sample.NetTxBytesPerSec != 333.33 {
			t.Errorf("rounded NetTxBytesPerSec = %v, want 333.33", sample.NetTxBytesPerSec)
		}
	})

	t.Run("CPU idle counter edge cases never underflow or exceed bounds", func(t *testing.T) {
		t.Parallel()
		// Zero total delta
		prev := monitor.CPUSnapshot{Total: 1000, Idle: 800}
		s1, _, _ := monitor.ComputeSample("srv-1", t2, monitor.RawProbeSnapshot{
			CPU1: monitor.CPUSnapshot{Total: 1000, Idle: 800},
		}, &prev, nil)
		if s1.CPUPercent != 0 {
			t.Errorf("zero total delta CPUPercent = %v, want 0", s1.CPUPercent)
		}

		// Idle delta > total delta
		s2, _, _ := monitor.ComputeSample("srv-1", t2, monitor.RawProbeSnapshot{
			CPU1: monitor.CPUSnapshot{Total: 1010, Idle: 850},
		}, &prev, nil)
		if s2.CPUPercent != 0 {
			t.Errorf("idleDelta > totalDelta CPUPercent = %v, want 0", s2.CPUPercent)
		}

		// Idle slightly regressed (Linux SMP iowait quirk)
		s3, _, _ := monitor.ComputeSample("srv-1", t2, monitor.RawProbeSnapshot{
			CPU1: monitor.CPUSnapshot{Total: 1050, Idle: 799},
		}, &prev, nil)
		if s3.CPUPercent != 100 {
			t.Errorf("idle regressed CPUPercent = %v, want 100", s3.CPUPercent)
		}
	})
}

func TestParseMetricOutput_RejectsMalformedOrMissingSections(t *testing.T) {
	t.Parallel()

	base := map[string]string{
		"stat1":   "===SP_STAT_1===\ncpu  100 10 20 500 20 5 5 0",
		"loadavg": "===SP_LOADAVG===\n0.10 0.20 0.30 1/100 1000",
		"meminfo": "===SP_MEMINFO===\nMemTotal: 1024000 kB\nMemAvailable: 512000 kB",
		"df":      "===SP_DF===\nFilesystem Type 1-blocks Used Available Capacity Mounted on\n/dev/sda1 ext4 1000 500 500 50% /",
		"net":     "===SP_NET_DEV===\nInter-| Receive | Transmit\n face |bytes packets|bytes packets",
		"uptime":  "===SP_UPTIME===\n100.5 200.5",
	}

	assemble := func(overrides map[string]string) string {
		order := []string{"stat1", "loadavg", "meminfo", "df", "net", "uptime"}
		parts := make([]string, 0, len(order))
		for _, k := range order {
			v := base[k]
			if ov, ok := overrides[k]; ok {
				v = ov
			}
			if v != "" {
				parts = append(parts, v)
			}
		}
		return strings.Join(parts, "\n")
	}

	cases := []struct {
		name   string
		stdout string
	}{
		{
			name:   "empty output",
			stdout: "",
		},
		{
			name:   "missing /proc/stat section",
			stdout: assemble(map[string]string{"stat1": ""}),
		},
		{
			name:   "empty /proc/stat section",
			stdout: assemble(map[string]string{"stat1": "===SP_STAT_1==="}),
		},
		{
			name:   "malformed /proc/stat too few columns",
			stdout: assemble(map[string]string{"stat1": "===SP_STAT_1===\ncpu 10 20 30"}),
		},
		{
			name:   "malformed /proc/stat non-numeric value",
			stdout: assemble(map[string]string{"stat1": "===SP_STAT_1===\ncpu 10 abc 30 40"}),
		},
		{
			name:   "malformed /proc/stat missing aggregate cpu line",
			stdout: assemble(map[string]string{"stat1": "===SP_STAT_1===\ncpu0 10 20 30 40"}),
		},
		{
			name:   "malformed optional stat2 section when marker present",
			stdout: assemble(map[string]string{"stat1": "===SP_STAT_1===\ncpu 10 20 30 40\n===SP_STAT_2===\ncpu bad"}),
		},
		{
			name:   "missing /proc/meminfo section",
			stdout: assemble(map[string]string{"meminfo": ""}),
		},
		{
			name:   "meminfo missing MemTotal",
			stdout: assemble(map[string]string{"meminfo": "===SP_MEMINFO===\nMemAvailable: 512000 kB"}),
		},
		{
			name:   "meminfo missing MemAvailable and MemFree",
			stdout: assemble(map[string]string{"meminfo": "===SP_MEMINFO===\nMemTotal: 1024000 kB\nBuffers: 100 kB"}),
		},
		{
			name:   "meminfo malformed number",
			stdout: assemble(map[string]string{"meminfo": "===SP_MEMINFO===\nMemTotal: notanumber kB\nMemAvailable: 100 kB"}),
		},
		{
			name:   "missing /proc/loadavg section",
			stdout: assemble(map[string]string{"loadavg": ""}),
		},
		{
			name:   "loadavg too few columns",
			stdout: assemble(map[string]string{"loadavg": "===SP_LOADAVG===\n0.10 0.20"}),
		},
		{
			name:   "loadavg NaN value",
			stdout: assemble(map[string]string{"loadavg": "===SP_LOADAVG===\nNaN 0.20 0.30"}),
		},
		{
			name:   "loadavg negative value",
			stdout: assemble(map[string]string{"loadavg": "===SP_LOADAVG===\n-0.10 0.20 0.30"}),
		},
		{
			name:   "missing /proc/uptime section",
			stdout: assemble(map[string]string{"uptime": ""}),
		},
		{
			name:   "uptime empty section",
			stdout: assemble(map[string]string{"uptime": "===SP_UPTIME==="}),
		},
		{
			name:   "uptime non-numeric",
			stdout: assemble(map[string]string{"uptime": "===SP_UPTIME===\nabc 123"}),
		},
		{
			name:   "uptime negative",
			stdout: assemble(map[string]string{"uptime": "===SP_UPTIME===\n-5.0 10.0"}),
		},
		{
			name:   "uptime float64 max int64 overflow",
			stdout: assemble(map[string]string{"uptime": "===SP_UPTIME===\n9223372036854775808.0 10.0"}),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := monitor.ParseMetricOutput(tc.stdout)
			if err == nil {
				t.Fatalf("ParseMetricOutput expected error for %q, got nil", tc.name)
			}
		})
	}
}

func TestParseMetricOutput_CPUFieldCountVariations(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		cpuLine  string
		wantCPU1 monitor.CPUSnapshot
	}{
		{
			name:     "4 columns without iowait",
			cpuLine:  "cpu  10 20 30 40",
			wantCPU1: monitor.CPUSnapshot{Total: 100, Idle: 40},
		},
		{
			name:     "5 columns with iowait",
			cpuLine:  "cpu  10 20 30 40 5",
			wantCPU1: monitor.CPUSnapshot{Total: 105, Idle: 45},
		},
		{
			name:     "7 columns",
			cpuLine:  "cpu  10 20 30 40 5 2 3",
			wantCPU1: monitor.CPUSnapshot{Total: 110, Idle: 45},
		},
		{
			name:     "8 columns through steal",
			cpuLine:  "cpu  10 20 30 40 5 2 3 4",
			wantCPU1: monitor.CPUSnapshot{Total: 114, Idle: 45},
		},
		{
			name:     "10 columns excludes guest and guest_nice from total",
			cpuLine:  "cpu  10 20 30 40 5 2 3 4 99 88",
			wantCPU1: monitor.CPUSnapshot{Total: 114, Idle: 45},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout := strings.Join([]string{
				"===SP_STAT_1===",
				tc.cpuLine,
				"===SP_LOADAVG===",
				"0.01 0.02 0.03 1/50 100",
				"===SP_MEMINFO===",
				"MemTotal: 1000 kB",
				"MemAvailable: 500 kB",
				"===SP_UPTIME===",
				"60.0 120.0",
			}, "\n")

			got, err := monitor.ParseMetricOutput(stdout)
			if err != nil {
				t.Fatalf("ParseMetricOutput failed: %v", err)
			}
			if got.CPU1 != tc.wantCPU1 {
				t.Errorf("CPU1 = %+v, want %+v", got.CPU1, tc.wantCPU1)
			}
			if got.CPU2 != nil {
				t.Errorf("CPU2 = %+v, want nil", got.CPU2)
			}
		})
	}
}

func TestParseMetricOutput_DFEdgeCases(t *testing.T) {
	t.Parallel()

	basePrefix := strings.Join([]string{
		"===SP_STAT_1===",
		"cpu  10 0 5 85 0 0 0 0",
		"===SP_LOADAVG===",
		"0.10 0.20 0.30 1/100 1000",
		"===SP_MEMINFO===",
		"MemTotal: 1024 kB",
		"MemAvailable: 512 kB",
		"===SP_UPTIME===",
		"100.0 200.0",
	}, "\n")

	t.Run("preserves consecutive spaces in mount points and handles zero/overflow total", func(t *testing.T) {
		t.Parallel()
		stdout := basePrefix + "\r\n===SP_DF===\r\n" + strings.Join([]string{
			"Filesystem Type 1-blocks Used Available Capacity Mounted on",
			"/dev/sda1  ext4 1000 500 500 50% /mnt/my  double   space  drive",
			"/dev/sdb1  ext4 0 0 0 - /mnt/zero",
			"/dev/sdc1  ext4 100 120 0 120% /mnt/over",
		}, "\r\n")

		got, err := monitor.ParseMetricOutput(stdout)
		if err != nil {
			t.Fatalf("ParseMetricOutput failed: %v", err)
		}
		if got.DiskUsedBytes != 0 || got.DiskTotalBytes != 0 {
			t.Errorf("missing root disk should yield (0, 0), got (%d, %d)", got.DiskUsedBytes, got.DiskTotalBytes)
		}
		if len(got.Disks) != 3 {
			t.Fatalf("len(Disks) = %d, want 3; got=%+v", len(got.Disks), got.Disks)
		}
		if got.Disks[0].MountPoint != "/mnt/my  double   space  drive" {
			t.Errorf("MountPoint = %q, want %q", got.Disks[0].MountPoint, "/mnt/my  double   space  drive")
		}
		if got.Disks[1].UsedPercent != 0 || math.IsNaN(got.Disks[1].UsedPercent) {
			t.Errorf("zero-total UsedPercent = %v, want 0", got.Disks[1].UsedPercent)
		}
		if got.Disks[2].UsedPercent != 100 {
			t.Errorf("over-total UsedPercent = %v, want 100 (clamped)", got.Disks[2].UsedPercent)
		}
	})

	t.Run("duplicate root mounts prefer non-zero root and never double count", func(t *testing.T) {
		t.Parallel()
		stdout := basePrefix + "\n===SP_DF===\n" + strings.Join([]string{
			"Filesystem Type 1-blocks Used Available Capacity Mounted on",
			"rootfs     rootfs 0 0 0 - /",
			"/dev/sda1  ext4 50000 20000 30000 40% /",
			"/dev/sdb1  ext4 90000 10000 80000 12% /",
		}, "\n")

		got, err := monitor.ParseMetricOutput(stdout)
		if err != nil {
			t.Fatalf("ParseMetricOutput failed: %v", err)
		}
		if got.DiskTotalBytes != 50000 || got.DiskUsedBytes != 20000 {
			t.Errorf("duplicate root = (used=%d, total=%d), want (20000, 50000)", got.DiskUsedBytes, got.DiskTotalBytes)
		}
	})

	t.Run("retains ext4 root mount with negative Available bytes clamped to zero", func(t *testing.T) {
		t.Parallel()
		stdout := basePrefix + "\n===SP_DF===\n" + strings.Join([]string{
			"Filesystem Type 1-blocks Used Available Capacity Mounted on",
			"/dev/sda1  ext4 50000000000 48500000000 -52428800 100% /",
			"/dev/sdb1  ext4 100000000000 97000000000 -104857600 100% /data",
		}, "\n")

		got, err := monitor.ParseMetricOutput(stdout)
		if err != nil {
			t.Fatalf("ParseMetricOutput failed: %v", err)
		}
		if got.DiskTotalBytes != 50000000000 || got.DiskUsedBytes != 48500000000 {
			t.Errorf("root disk = (used=%d, total=%d), want (48500000000, 50000000000)", got.DiskUsedBytes, got.DiskTotalBytes)
		}
		if len(got.Disks) != 2 {
			t.Fatalf("len(Disks) = %d, want 2; got=%+v", len(got.Disks), got.Disks)
		}
		root := got.Disks[0]
		if root.Device != "/dev/sda1" || root.MountPoint != "/" || root.FSType != "ext4" ||
			root.TotalBytes != 50000000000 || root.UsedBytes != 48500000000 ||
			root.AvailBytes != 0 || root.UsedPercent != 97.0 {
			t.Errorf("root DiskMount = %+v, want device=/dev/sda1 mount=/ fs=ext4 total=50000000000 used=48500000000 avail=0 pct=97.0", root)
		}
		data := got.Disks[1]
		if data.MountPoint != "/data" || data.TotalBytes != 100000000000 ||
			data.UsedBytes != 97000000000 || data.AvailBytes != 0 || data.UsedPercent != 97.0 {
			t.Errorf("data DiskMount = %+v, want mount=/data total=100000000000 used=97000000000 avail=0 pct=97.0", data)
		}
	})

	t.Run("empty or absent df section yields non-nil empty Disks slice", func(t *testing.T) {
		t.Parallel()
		for _, stdout := range []string{basePrefix + "\n===SP_DF===\n", basePrefix} {
			got, err := monitor.ParseMetricOutput(stdout)
			if err != nil {
				t.Fatalf("ParseMetricOutput failed: %v", err)
			}
			if got.Disks == nil || len(got.Disks) != 0 {
				t.Errorf("Disks = %#v, want non-nil empty slice", got.Disks)
			}
		}
	})
}

func TestMetricSample_JSONContract(t *testing.T) {
	t.Parallel()

	sample, _, _ := monitor.ComputeSample(
		"srv-123",
		time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC),
		monitor.RawProbeSnapshot{
			CPU1:           monitor.CPUSnapshot{Total: 100, Idle: 50},
			Load1:          0.5,
			Load5:          0.4,
			Load15:         0.3,
			MemUsedBytes:   1024,
			MemTotalBytes:  2048,
			DiskUsedBytes:  4096,
			DiskTotalBytes: 8192,
			Disks: []monitor.DiskMount{
				{
					Device:      "/dev/sda1",
					MountPoint:  "/",
					FSType:      "ext4",
					UsedBytes:   4096,
					TotalBytes:  8192,
					AvailBytes:  4096,
					UsedPercent: 50.0,
				},
			},
			UptimeSec: 3600,
		},
		nil,
		nil,
	)

	data, err := json.Marshal(sample)
	if err != nil {
		t.Fatalf("json.Marshal(sample) failed: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	wantSampleKeys := []string{
		"id", "server_id", "collected_at", "cpu_percent",
		"load_1", "load_5", "load_15",
		"mem_used_bytes", "mem_total_bytes",
		"disk_used_bytes", "disk_total_bytes",
		"disks", "net_rx_bytes_per_sec", "net_tx_bytes_per_sec", "uptime_sec",
	}
	for _, k := range wantSampleKeys {
		if _, ok := decoded[k]; !ok {
			t.Errorf("marshaled MetricSample missing JSON key %q; json=%s", k, string(data))
		}
	}
	if len(decoded) != len(wantSampleKeys) {
		t.Errorf("marshaled MetricSample has %d keys, want %d; json=%s", len(decoded), len(wantSampleKeys), string(data))
	}

	disksRaw, ok := decoded["disks"].([]any)
	if !ok || len(disksRaw) != 1 {
		t.Fatalf("disks JSON field = %#v, want 1-element array", decoded["disks"])
	}
	diskObj, ok := disksRaw[0].(map[string]any)
	if !ok {
		t.Fatalf("disks[0] = %#v, want object", disksRaw[0])
	}
	wantDiskKeys := []string{
		"device", "mount_point", "fs_type",
		"used_bytes", "total_bytes", "avail_bytes", "used_percent",
	}
	for _, k := range wantDiskKeys {
		if _, ok := diskObj[k]; !ok {
			t.Errorf("marshaled DiskMount missing JSON key %q; json=%s", k, string(data))
		}
	}
	if len(diskObj) != len(wantDiskKeys) {
		t.Errorf("marshaled DiskMount has %d keys, want %d; json=%s", len(diskObj), len(wantDiskKeys), string(data))
	}

	// Verify empty/nil Disks serializes as JSON array [] rather than null.
	emptySample, _, _ := monitor.ComputeSample("srv-empty", time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC), monitor.RawProbeSnapshot{}, nil, nil)
	emptyJSON, err := json.Marshal(emptySample)
	if err != nil {
		t.Fatalf("json.Marshal(emptySample) failed: %v", err)
	}
	if !strings.Contains(string(emptyJSON), `"disks":[]`) {
		t.Errorf("empty Disks JSON = %s, want `\"disks\":[]`", string(emptyJSON))
	}
}
