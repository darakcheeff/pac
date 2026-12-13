package metrics

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// HostMetrics represents a point-in-time snapshot of system telemetry.
type HostMetrics struct {
	CPUPercent  float64
	MemUsedMB   int64
	MemTotalMB  int64
	MemPercent  float64
	DiskUsedGB  float64
	DiskTotalGB float64
	DiskPercent float64
	Load1       string
	Load5       string
	Load15      string
	CollectedAt time.Time
}

// CPUSample stores raw /proc/stat counters for delta CPU calculation.
type CPUSample struct {
	Total uint64
	Idle  uint64
}

const remoteMetricsCmd = `sh -c 'head -n1 /proc/stat 2>/dev/null; echo "---MEM---"; grep -E "^(MemTotal|MemAvailable|MemFree|Buffers|Cached):" /proc/meminfo 2>/dev/null; echo "---LOAD---"; cat /proc/loadavg 2>/dev/null; echo "---DF---"; df -P -B1 / 2>/dev/null | tail -n1'`

// CollectSSH gathers host metrics over a separate SSH exec channel without installing any agent.
func CollectSSH(ctx context.Context, client *ssh.Client, prevCPU *CPUSample) (*HostMetrics, *CPUSample, error) {
	if client == nil {
		return nil, prevCPU, fmt.Errorf("ssh client is nil")
	}

	sess, err := client.NewSession()
	if err != nil {
		return nil, prevCPU, fmt.Errorf("failed to open metrics ssh session: %w", err)
	}
	defer sess.Close()

	type result struct {
		out []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		out, oErr := sess.Output(remoteMetricsCmd)
		ch <- result{out: out, err: oErr}
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return nil, prevCPU, ctx.Err()
	case res := <-ch:
		if res.err != nil && len(res.out) == 0 {
			return nil, prevCPU, res.err
		}
		return ParseLinuxMetrics(string(res.out), prevCPU)
	}
}

// CollectLocal gathers metrics directly from the local Linux host.
func CollectLocal(prevCPU *CPUSample) (*HostMetrics, *CPUSample, error) {
	statBytes, _ := os.ReadFile("/proc/stat")
	memBytes, _ := os.ReadFile("/proc/meminfo")
	loadBytes, _ := os.ReadFile("/proc/loadavg")

	var statLine string
	if len(statBytes) > 0 {
		if idx := strings.IndexByte(string(statBytes), '\n'); idx >= 0 {
			statLine = string(statBytes[:idx])
		} else {
			statLine = string(statBytes)
		}
	}

	var b strings.Builder
	b.WriteString(statLine)
	b.WriteString("\n---MEM---\n")
	b.Write(memBytes)
	b.WriteString("\n---LOAD---\n")
	b.Write(loadBytes)
	b.WriteString("\n---DF---\n")

	m, nextCPU, err := ParseLinuxMetrics(b.String(), prevCPU)
	if err != nil {
		return nil, nextCPU, err
	}

	var fs unix.Statfs_t
	if fErr := unix.Statfs("/", &fs); fErr == nil && fs.Blocks > 0 && fs.Bsize > 0 {
		total := fs.Blocks * uint64(fs.Bsize)
		avail := fs.Bfree * uint64(fs.Bsize)
		if total >= avail {
			used := total - avail
			m.DiskTotalGB = float64(total) / (1024 * 1024 * 1024)
			m.DiskUsedGB = float64(used) / (1024 * 1024 * 1024)
			if total > 0 {
				m.DiskPercent = clampPercent((float64(used) / float64(total)) * 100.0)
			}
		}
	}

	return m, nextCPU, nil
}

// ParseLinuxMetrics parses the combined output produced by remoteMetricsCmd.
func ParseLinuxMetrics(raw string, prevCPU *CPUSample) (*HostMetrics, *CPUSample, error) {
	sections := map[string]string{}
	curKey := "CPU"
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case "---MEM---":
			curKey = "MEM"
			continue
		case "---LOAD---":
			curKey = "LOAD"
			continue
		case "---DF---":
			curKey = "DF"
			continue
		}
		if trimmed == "" {
			continue
		}
		if existing, ok := sections[curKey]; ok && existing != "" {
			sections[curKey] = existing + "\n" + trimmed
		} else {
			sections[curKey] = trimmed
		}
	}

	m := &HostMetrics{
		CollectedAt: time.Now(),
	}

	// 1. CPU from /proc/stat
	var nextCPU *CPUSample
	if cpuLine, ok := sections["CPU"]; ok {
		if sample := parseCPUSample(cpuLine); sample != nil {
			nextCPU = sample
			if prevCPU != nil && sample.Total > prevCPU.Total {
				deltaTotal := sample.Total - prevCPU.Total
				deltaIdle := uint64(0)
				if sample.Idle >= prevCPU.Idle {
					deltaIdle = sample.Idle - prevCPU.Idle
				}
				m.CPUPercent = clampPercent(100.0 * (1.0 - float64(deltaIdle)/float64(deltaTotal)))
			}
		}
	}

	// 2. Memory from /proc/meminfo (values in kB)
	var memTotalKB, memAvailKB, memFreeKB, buffersKB, cachedKB int64
	hasAvail := false
	if memBlock, ok := sections["MEM"]; ok {
		for _, line := range strings.Split(memBlock, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			val, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				memTotalKB = val
			case "MemAvailable:":
				memAvailKB = val
				hasAvail = true
			case "MemFree:":
				memFreeKB = val
			case "Buffers:":
				buffersKB = val
			case "Cached:":
				cachedKB = val
			}
		}
	}
	if memTotalKB > 0 {
		var usedKB int64
		if hasAvail {
			usedKB = memTotalKB - memAvailKB
		} else {
			usedKB = memTotalKB - (memFreeKB + buffersKB + cachedKB)
		}
		if usedKB < 0 {
			usedKB = 0
		}
		m.MemTotalMB = memTotalKB / 1024
		m.MemUsedMB = usedKB / 1024
		m.MemPercent = clampPercent((float64(usedKB) / float64(memTotalKB)) * 100.0)
	}

	// 3. Load average from /proc/loadavg
	if loadLine, ok := sections["LOAD"]; ok {
		fields := strings.Fields(loadLine)
		if len(fields) >= 3 {
			m.Load1 = fields[0]
			m.Load5 = fields[1]
			m.Load15 = fields[2]
		}
	}

	// 4. Root disk usage from df -P -B1 /
	if dfLine, ok := sections["DF"]; ok {
		fields := strings.Fields(dfLine)
		if len(fields) >= 6 {
			sizeBytes, sErr := strconv.ParseUint(fields[len(fields)-5], 10, 64)
			usedBytes, uErr := strconv.ParseUint(fields[len(fields)-4], 10, 64)
			if sErr == nil && uErr == nil && sizeBytes > 0 {
				m.DiskTotalGB = float64(sizeBytes) / (1024 * 1024 * 1024)
				m.DiskUsedGB = float64(usedBytes) / (1024 * 1024 * 1024)
				m.DiskPercent = clampPercent((float64(usedBytes) / float64(sizeBytes)) * 100.0)
			}
		}
	}

	if memTotalKB == 0 && m.Load1 == "" {
		return nil, nextCPU, fmt.Errorf("unsupported host metrics format")
	}

	return m, nextCPU, nil
}

func parseCPUSample(line string) *CPUSample {
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return nil
	}
	var total, idle uint64
	for i := 1; i < len(fields); i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			continue
		}
		total += v
		if i == 4 || i == 5 { // idle + iowait
			idle += v
		}
	}
	if total == 0 {
		return nil
	}
	return &CPUSample{Total: total, Idle: idle}
}

func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
