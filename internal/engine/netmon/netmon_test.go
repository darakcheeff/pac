package netmon

import (
	"testing"
	"time"
)

func TestEvaluateForSession_PreservesSameIPOnGatewayDrop(t *testing.T) {
	m := NewMonitor()
	m.localIPsFunc = func() map[string]bool {
		return map[string]bool{"192.168.1.50": true}
	}
	m.probeFunc = func() bool { return false }

	st := m.EvaluateForSession("s1", "192.168.1.50", "10.0.0.1")
	if st != StateWaitingNetwork {
		t.Fatalf("expected StateWaitingNetwork when first hop unreachable, got %v", st)
	}
}

func TestEvaluateForSession_DetectsLocalIPChange(t *testing.T) {
	m := NewMonitor()
	m.localIPsFunc = func() map[string]bool {
		return map[string]bool{"172.20.10.2": true} // switched from Wi-Fi to 4G
	}
	m.probeFunc = func() bool { return true }

	st := m.EvaluateForSession("s1", "192.168.1.50", "10.0.0.1")
	if st != StateLocalIPChanged {
		t.Fatalf("expected StateLocalIPChanged when local IP changed, got %v", st)
	}
}

func TestEvaluateForSession_WaitsWhenAllInterfacesDown(t *testing.T) {
	m := NewMonitor()
	m.localIPsFunc = func() map[string]bool {
		return map[string]bool{"127.0.0.1": true}
	}
	m.probeFunc = func() bool { return false }

	st := m.EvaluateForSession("s1", "192.168.1.50", "10.0.0.1")
	if st != StateWaitingNetwork {
		t.Fatalf("expected StateWaitingNetwork when all non-loopback IPs down, got %v", st)
	}
}

func TestEvaluateForSession_PeerHealthQuorumOverridesProbe(t *testing.T) {
	m := NewMonitor()
	m.localIPsFunc = func() map[string]bool {
		return map[string]bool{"192.168.1.50": true}
	}
	probeCalled := false
	m.probeFunc = func() bool {
		probeCalled = true
		return false
	}

	// Sibling session on another host is healthy right now
	m.ReportHealthy("s2", "10.0.0.2")

	st := m.EvaluateForSession("s1", "192.168.1.50", "10.0.0.1")
	if st != StateNetworkUp {
		t.Fatalf("expected StateNetworkUp when sibling peer is healthy, got %v", st)
	}
	if probeCalled {
		t.Fatalf("expected peer quorum to short-circuit without probing gateway")
	}
}

func TestEvaluateForSession_ProbeCaching(t *testing.T) {
	m := NewMonitor()
	m.probeTTL = 10 * time.Second
	calls := 0
	m.probeFunc = func() bool {
		calls++
		return true
	}

	if !m.IsFirstHopReachable() || !m.IsFirstHopReachable() || !m.IsFirstHopReachable() {
		t.Fatalf("expected reachable")
	}
	if calls != 1 {
		t.Fatalf("expected probe to be cached (1 call), got %d", calls)
	}
}
