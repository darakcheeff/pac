package netmon

import (
	"bufio"
	"encoding/binary"
	"errors"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// NetworkState describes the evaluated local network status for a remote session.
type NetworkState int

const (
	// StateNetworkUp means local network and first hop (or sibling tabs) are reachable;
	// a silent host is genuinely unresponsive.
	StateNetworkUp NetworkState = iota
	// StateWaitingNetwork means local link or first hop (gateway) is unreachable or
	// multiple distinct remote hosts stalled together — preserve TCP sockets so they
	// survive if the link returns with the same local IP.
	StateWaitingNetwork
	// StateLocalIPChanged means the local IP bound to this TCP socket no longer exists
	// on any local interface (e.g., Wi-Fi -> 4G or VPN IP changed) — socket is dead.
	StateLocalIPChanged
)

// Event represents a local network topology change detected via AF_NETLINK.
type Event struct {
	Available bool
	LocalIPs  map[string]bool
	Timestamp time.Time
}

type peerEntry struct {
	remoteHost    string
	lastHealthyAt time.Time
	stalledSince  time.Time
}

// Monitor watches Linux AF_NETLINK route/address/link changes, caches first-hop gateway
// reachability probes, and tracks peer session health quorum across all open tabs.
type Monitor struct {
	mu sync.RWMutex

	// Peer session health quorum
	peers map[string]*peerEntry

	// Cached first-hop probe result
	probeMu      sync.Mutex
	lastProbeAt  time.Time
	lastProbeOK  bool
	probeTTL     time.Duration
	probeFunc    func() bool // injectable for unit tests
	localIPsFunc func() map[string]bool

	// Subscribers to netlink changes
	listeners []func(Event)
	stopCh    chan struct{}
	started   bool
}

var (
	defaultOnce sync.Once
	defaultMon  *Monitor
)

// Default returns the process-wide Monitor singleton.
func Default() *Monitor {
	defaultOnce.Do(func() {
		defaultMon = NewMonitor()
	})
	return defaultMon
}

// NewMonitor constructs an isolated Monitor (also used in tests).
func NewMonitor() *Monitor {
	m := &Monitor{
		peers:        make(map[string]*peerEntry),
		probeTTL:     5 * time.Second,
		localIPsFunc: enumerateLocalIPs,
	}
	m.probeFunc = m.probeDefaultGateway
	return m
}

// Start begins listening on Linux AF_NETLINK for interface/IP/route changes.
func (m *Monitor) Start() {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	stopCh := make(chan struct{})
	m.stopCh = stopCh
	m.mu.Unlock()

	go m.netlinkLoop(stopCh)
}

// Stop terminates the background netlink listener.
func (m *Monitor) Stop() {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	m.started = false
	close(m.stopCh)
	m.mu.Unlock()
}

// Subscribe registers a callback invoked on debounced network state changes.
func (m *Monitor) Subscribe(fn func(Event)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	m.listeners = append(m.listeners, fn)
	m.mu.Unlock()
}

// ReportHealthy records that a remote session received data or a keepalive reply.
func (m *Monitor) ReportHealthy(sessionID, remoteHost string) {
	if sessionID == "" {
		return
	}
	now := time.Now()
	m.mu.Lock()
	p, ok := m.peers[sessionID]
	if !ok {
		p = &peerEntry{remoteHost: remoteHost}
		m.peers[sessionID] = p
	}
	p.remoteHost = remoteHost
	p.lastHealthyAt = now
	p.stalledSince = time.Time{}
	m.mu.Unlock()
}

// ReportStalled records that a remote session missed a keepalive probe.
func (m *Monitor) ReportStalled(sessionID, remoteHost string) {
	if sessionID == "" {
		return
	}
	now := time.Now()
	m.mu.Lock()
	p, ok := m.peers[sessionID]
	if !ok {
		p = &peerEntry{remoteHost: remoteHost}
		m.peers[sessionID] = p
	}
	p.remoteHost = remoteHost
	if p.stalledSince.IsZero() {
		p.stalledSince = now
	}
	m.mu.Unlock()
}

// RemoveSession deletes a closed session from the peer health table.
func (m *Monitor) RemoveSession(sessionID string) {
	m.mu.Lock()
	delete(m.peers, sessionID)
	m.mu.Unlock()
}

// HasHealthyPeer returns true if at least one other remote session on a different host
// confirmed network health within window.
func (m *Monitor) HasHealthyPeer(excludeSessionID, excludeRemoteHost string, window time.Duration) bool {
	cutoff := time.Now().Add(-window)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, p := range m.peers {
		if id == excludeSessionID {
			continue
		}
		if excludeRemoteHost != "" && p.remoteHost == excludeRemoteHost {
			continue
		}
		if p.stalledSince.IsZero() && p.lastHealthyAt.After(cutoff) {
			return true
		}
	}
	return false
}

// MultiplePeersStalled returns true if 2+ distinct remote hosts are currently stalled
// (strong signal of a local link/gateway/VPN outage).
func (m *Monitor) MultiplePeersStalled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stalledHosts := make(map[string]bool)
	for _, p := range m.peers {
		if !p.stalledSince.IsZero() && p.remoteHost != "" {
			stalledHosts[p.remoteHost] = true
		}
	}
	return len(stalledHosts) >= 2
}

// IsFirstHopReachable checks whether the local default gateway (first hop) responds,
// caching the result for probeTTL (5s) so multiple tabs do not spam the gateway.
func (m *Monitor) IsFirstHopReachable() bool {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()

	if time.Since(m.lastProbeAt) < m.probeTTL {
		return m.lastProbeOK
	}
	ok := m.probeFunc()
	m.lastProbeAt = time.Now()
	m.lastProbeOK = ok
	return ok
}

// InvalidateProbeCache forces the next first-hop check to run immediately.
func (m *Monitor) InvalidateProbeCache() {
	m.probeMu.Lock()
	m.lastProbeAt = time.Time{}
	m.probeMu.Unlock()
}

// EvaluateForSession applies the 3-signal decision:
//  1. Local IP check (if socket's bound non-loopback IP disappeared while another non-loopback IP exists -> IP changed)
//  2. Peer Health Quorum (healthy sibling on another host -> network up; 2+ distinct hosts stalled -> waiting network)
//  3. First-hop gateway probe (unreachable -> waiting network; reachable -> network up)
func (m *Monitor) EvaluateForSession(sessionID, localIP, remoteHost string) NetworkState {
	ips := m.localIPsFunc()

	// 1. Check whether local socket IP is still present
	if localIP != "" && localIP != "127.0.0.1" && localIP != "::1" {
		if !ips[localIP] {
			if hasAnyNonLoopbackIP(ips) {
				// Another IP is active (e.g., Wi-Fi -> 4G or VPN IP changed): old TCP 4-tuple cannot recover
				return StateLocalIPChanged
			}
			// No non-loopback IP at all right now: interface is down, wait for same IP to return
			return StateWaitingNetwork
		}
	}

	// 2. Peer Health Quorum (0ms, zero packets)
	if m.HasHealthyPeer(sessionID, remoteHost, 20*time.Second) {
		return StateNetworkUp
	}
	if m.MultiplePeersStalled() {
		if !m.IsFirstHopReachable() {
			return StateWaitingNetwork
		}
	}

	// 3. First-hop gateway probe (cached 5s)
	if !m.IsFirstHopReachable() {
		return StateWaitingNetwork
	}
	return StateNetworkUp
}

func (m *Monitor) netlinkLoop(stopCh chan struct{}) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_ROUTE)
	if err != nil {
		log.Printf("[NETMON] AF_NETLINK unavailable: %v", err)
		return
	}
	defer syscall.Close(fd)

	// Linux <linux/rtnetlink.h> multicast groups
	const (
		rtmgrpLink       = 0x1
		rtmgrpIPv4IfAddr = 0x10
		rtmgrpIPv4Route  = 0x40
	)
	sa := &syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Groups: rtmgrpLink | rtmgrpIPv4IfAddr | rtmgrpIPv4Route,
	}
	if err := syscall.Bind(fd, sa); err != nil {
		log.Printf("[NETMON] AF_NETLINK bind failed: %v", err)
		return
	}

	// Use receive timeout so we can notice stopCh cleanly
	tv := syscall.NsecToTimeval((500 * time.Millisecond).Nanoseconds())
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)

	buf := make([]byte, 8192)
	var lastEmit time.Time
	var lastAvail *bool

	for {
		select {
		case <-stopCh:
			return
		default:
		}

		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return
		}
		if n <= 0 {
			continue
		}

		m.InvalidateProbeCache()
		ips := m.localIPsFunc()
		avail := hasAnyNonLoopbackIP(ips) && DefaultGatewayIP() != ""

		// Debounce identical repeats within 3s, but never drop a Down <-> Up transition
		now := time.Now()
		if lastAvail != nil && *lastAvail == avail && now.Sub(lastEmit) < 3*time.Second {
			continue
		}
		availCopy := avail
		lastAvail = &availCopy
		lastEmit = now

		ev := Event{
			Available: avail,
			LocalIPs:  ips,
			Timestamp: now,
		}
		m.mu.RLock()
		subs := make([]func(Event), len(m.listeners))
		copy(subs, m.listeners)
		m.mu.RUnlock()

		for _, fn := range subs {
			go fn(ev)
		}
	}
}

func enumerateLocalIPs() map[string]bool {
	res := make(map[string]bool)
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return res
	}
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP != nil {
			res[ipNet.IP.String()] = true
		}
	}
	return res
}

func hasAnyNonLoopbackIP(ips map[string]bool) bool {
	for s := range ips {
		ip := net.ParseIP(s)
		if ip != nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

// DefaultGatewayIP parses /proc/net/route to find the IPv4 default gateway (first hop).
func DefaultGatewayIP() string {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	// Skip header
	if !scanner.Scan() {
		return ""
	}
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		// Destination 00000000 == default route
		if fields[1] != "00000000" {
			continue
		}
		gwHex, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || gwHex == 0 {
			continue
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(gwHex))
		return net.IPv4(b[0], b[1], b[2], b[3]).String()
	}
	return ""
}

// probeDefaultGateway checks whether the first hop (default gateway) responds.
// Uses unprivileged ICMP ping first, then falls back to fast TCP probes (where even
// ECONNREFUSED proves the gateway replied at L3/L4).
func (m *Monitor) probeDefaultGateway() bool {
	gw := DefaultGatewayIP()
	if gw == "" {
		return false
	}

	// 1. Try unprivileged ICMP echo (works without root on modern Linux when ping_group_range allows it)
	if probeUnprivilegedICMP(gw, 1200*time.Millisecond) {
		return true
	}

	// 2. Fallback: short TCP probes on common router ports (53, 80, 443, 22).
	// Both a successful handshake AND an immediate ECONNREFUSED prove the gateway is reachable!
	for _, port := range []string{"53", "80", "443", "22"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(gw, port), 800*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return true
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return true
		}
	}
	return false
}

func probeUnprivilegedICMP(ipStr string, timeout time.Duration) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_ICMP)
	if err != nil {
		return false
	}
	defer syscall.Close(fd)

	tv := syscall.NsecToTimeval(timeout.Nanoseconds())
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &tv)

	// ICMP Echo Request (type=8, code=0)
	pkt := []byte{8, 0, 0, 0, 0, 1, 0, 1, 'p', 'a', 'c'}
	csum := icmpChecksum(pkt)
	pkt[2] = byte(csum >> 8)
	pkt[3] = byte(csum & 0xff)

	var dst [4]byte
	copy(dst[:], ip4)
	sa := &syscall.SockaddrInet4{Addr: dst}
	if err := syscall.Sendto(fd, pkt, 0, sa); err != nil {
		return false
	}

	reply := make([]byte, 128)
	n, _, err := syscall.Recvfrom(fd, reply, 0)
	return err == nil && n > 0
}

func icmpChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for (sum >> 16) != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}
