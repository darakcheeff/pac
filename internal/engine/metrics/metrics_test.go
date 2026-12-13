package metrics

import (
	"math"
	"testing"
)

func TestParseLinuxMetricsDeltaAndAvailable(t *testing.T) {
	sample1 := `cpu  1000 0 500 8000 500 0 0 0 0 0
---MEM---
MemTotal:       16384000 kB
MemFree:         2048000 kB
MemAvailable:    8192000 kB
Buffers:          512000 kB
Cached:          4096000 kB
---LOAD---
0.42 0.31 0.25 1/512 12345
---DF---
/dev/nvme0n1p2 107374182400 53687091200 53687091200 50% /`

	m1, cpu1, err := ParseLinuxMetrics(sample1, nil)
	if err != nil {
		t.Fatalf("unexpected error on sample1: %v", err)
	}
	if cpu1 == nil {
		t.Fatalf("expected non-nil cpu1 sample")
	}
	if m1.CPUPercent != 0 {
		t.Fatalf("expected 0%% CPU on first sample, got %.2f", m1.CPUPercent)
	}
	if math.Abs(m1.MemPercent-50.0) > 0.1 {
		t.Fatalf("expected ~50%% RAM, got %.2f%%", m1.MemPercent)
	}
	if m1.Load1 != "0.42" || m1.Load5 != "0.31" || m1.Load15 != "0.25" {
		t.Fatalf("unexpected load values: %s %s %s", m1.Load1, m1.Load5, m1.Load15)
	}
	if math.Abs(m1.DiskPercent-50.0) > 0.1 || math.Abs(m1.DiskTotalGB-100.0) > 0.1 {
		t.Fatalf("unexpected disk metrics: %.2f/%.2f GB (%.2f%%)", m1.DiskUsedGB, m1.DiskTotalGB, m1.DiskPercent)
	}

	// Second sample: total +1000 (10000 -> 11000), idle +750 (8500 -> 9250) => 25% busy
	sample2 := `cpu  1200 0 550 8700 550 0 0 0 0 0
---MEM---
MemTotal:       16384000 kB
MemFree:         2048000 kB
Buffers:          512000 kB
Cached:          5632000 kB
---LOAD---
1.10 0.80 0.50 2/512 12399
---DF---
/dev/nvme0n1p2 107374182400 80530636800 26843545600 75% /`

	m2, _, err := ParseLinuxMetrics(sample2, cpu1)
	if err != nil {
		t.Fatalf("unexpected error on sample2: %v", err)
	}
	if math.Abs(m2.CPUPercent-25.0) > 0.1 {
		t.Fatalf("expected ~25%% CPU delta, got %.2f%%", m2.CPUPercent)
	}
	// Fallback used = 16384000 - (2048000 + 512000 + 5632000) = 8192000 kB (50%)
	if math.Abs(m2.MemPercent-50.0) > 0.1 {
		t.Fatalf("expected ~50%% RAM fallback, got %.2f%%", m2.MemPercent)
	}
	if math.Abs(m2.DiskPercent-75.0) > 0.1 {
		t.Fatalf("expected ~75%% disk, got %.2f%%", m2.DiskPercent)
	}
}

func TestParseLinuxMetricsUnsupported(t *testing.T) {
	if _, _, err := ParseLinuxMetrics("", nil); err == nil {
		t.Fatalf("expected error on empty metrics output")
	}
}

func TestCollectLocal(t *testing.T) {
	m, cpu, err := CollectLocal(nil)
	if err != nil {
		t.Fatalf("CollectLocal failed: %v", err)
	}
	if m.MemTotalMB <= 0 {
		t.Fatalf("expected positive MemTotalMB, got %d", m.MemTotalMB)
	}
	if m.DiskTotalGB <= 0 {
		t.Fatalf("expected positive DiskTotalGB, got %.2f", m.DiskTotalGB)
	}
	if cpu == nil {
		t.Fatalf("expected non-nil CPU sample on Linux")
	}
}
