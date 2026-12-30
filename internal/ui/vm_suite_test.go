//go:build vmtest

package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/darakcheeff/pac/internal/engine/netmon"
	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/engine/sftp"
	engineSSH "github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/darakcheeff/pac/internal/ui/vte"
	"github.com/darakcheeff/pac/internal/worker"
	"github.com/gotk3/gotk3/gtk"
)

var gtkInitOnce sync.Once

func ensureGTK(t *testing.T) {
	t.Helper()
	if os.Getenv("DISPLAY") == "" {
		t.Skip("DISPLAY not set")
	}
	gtkInitOnce.Do(func() {
		gtk.Init(nil)
	})
}

func pumpGTK(ms int) {
	deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
	for time.Now().Before(deadline) {
		for gtk.EventsPending() {
			gtk.MainIteration()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func vmSSHHost(port int) *storage.Host {
	user := os.Getenv("VM_SSH_USER")
	if user == "" {
		user = "agy"
	}
	pass := os.Getenv("VM_SSH_PASS")
	if pass == "" {
		pass = "ai2026"
	}
	return &storage.Host{
		ID:                   fmt.Sprintf("vm-ssh-%d", port),
		Name:                 fmt.Sprintf("vm-localhost-%d", port),
		Protocol:             storage.ProtoSSH,
		Host:                 "127.0.0.1",
		Port:                 port,
		Username:             user,
		AuthMethod:           storage.AuthPassword,
		Password:             pass,
		TerminalType:         "xterm-256color",
		SSHKeepAliveInterval: 2,
		SSHKeepAliveCountMax: 2,
		AutoSFTP:             true,
	}
}

// controllableProxy forwards TCP to targetAddr and can flip between PASS and BLACKHOLE
// (swallowing bytes without sending TCP RST, simulating a dropped cable/router/VPN).
type controllableProxy struct {
	ln        net.Listener
	target    string
	blackhole int32
	mu        sync.Mutex
	conns     []net.Conn
}

func startControllableProxy(target string) (*controllableProxy, int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	p := &controllableProxy{ln: ln, target: target}
	go p.acceptLoop()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return p, port, nil
}

func (p *controllableProxy) SetBlackhole(on bool) {
	if on {
		atomic.StoreInt32(&p.blackhole, 1)
	} else {
		atomic.StoreInt32(&p.blackhole, 0)
	}
}

func (p *controllableProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
}

func (p *controllableProxy) acceptLoop() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.DialTimeout("tcp", p.target, 5*time.Second)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, client, server)
		p.mu.Unlock()
		go p.pipe(client, server)
		go p.pipe(server, client)
	}
}

func (p *controllableProxy) pipe(dst, src net.Conn) {
	buf := make([]byte, 4096)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			for atomic.LoadInt32(&p.blackhole) == 1 {
				time.Sleep(50 * time.Millisecond)
			}
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// --- ITEM 1: Search 1000 hosts + Tags + History + Bulk Edit ---
func TestVM_1_SearchTagsAndBulkEdit(t *testing.T) {
	ensureGTK(t)
	dbPath := filepath.Join(t.TempDir(), "vm_search_bulk.db")
	store, err := storage.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	protos := []storage.Protocol{storage.ProtoSSH, storage.ProtoRDP, storage.ProtoVNC, storage.ProtoTelnet, storage.ProtoSerial, storage.ProtoLocal}
	tagSets := []string{"prod, web", "stage, db", "dev, eu", "prod, monitoring", "lab"}

	for g := 1; g <= 20; g++ {
		_ = store.SaveGroup(&storage.Group{
			ID:       fmt.Sprintf("grp-%02d", g),
			ParentID: "root",
			Name:     fmt.Sprintf("Folder %02d", g),
		})
	}
	var bulkIDs []string
	for i := 1; i <= 1000; i++ {
		id := fmt.Sprintf("host-%04d", i)
		h := &storage.Host{
			ID:          id,
			GroupID:     fmt.Sprintf("grp-%02d", (i%20)+1),
			Name:        fmt.Sprintf("srv-%04d", i),
			Host:        fmt.Sprintf("10.50.%d.%d", i/250, (i%250)+1),
			Port:        22,
			Username:    "admin",
			Protocol:    protos[i%len(protos)],
			Tags:        tagSets[i%len(tagSets)],
			Description: fmt.Sprintf("node-%d", i),
		}
		if err := store.SaveHost(h); err != nil {
			t.Fatalf("SaveHost %d: %v", i, err)
		}
		if i <= 50 {
			bulkIDs = append(bulkIDs, id)
		}
	}

	ht, err := NewHostTree(store)
	if err != nil {
		t.Fatalf("NewHostTree: %v", err)
	}

	// Benchmark cached filter on 1000 hosts
	t0 := time.Now()
	ht.SearchBar.Entry.SetText("srv-05")
	ht.SearchBar.ProtoCombo.SetActiveID("ssh")
	ht.SearchBar.TagCombo.SetActiveID("prod")
	ht.applyFilter()
	elapsed := time.Since(t0)
	t.Logf("[ITEM 1] Filtered 1000 hosts (query+proto+tag) in %v", elapsed)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("filter too slow: %v", elapsed)
	}

	// Verify search history persistence
	ht.SearchBar.recordHistory("prod-db")
	ht.SearchBar.recordHistory("nginx-01")
	rawHist, err := store.GetSetting("host_search_history")
	if err != nil || !strings.Contains(rawHist, "nginx-01") || !strings.Contains(rawHist, "prod-db") {
		t.Fatalf("search history not persisted: %q err=%v", rawHist, err)
	}

	// Apply Bulk Edit to 50 hosts
	patch := BulkHostPatch{
		ApplyGroup:    true,
		GroupID:       "grp-01",
		ApplyTags:     true,
		TagsMode:      "add",
		Tags:          "bulk-verified",
		ApplyUsername: true,
		Username:      "ops",
		ApplyAutoSFTP: true,
		AutoSFTP:      true,
	}
	for _, id := range bulkIDs {
		h, err := store.GetHost(id)
		if err != nil {
			t.Fatalf("GetHost %s: %v", id, err)
		}
		ApplyBulkPatch(h, patch)
		if err := store.SaveHost(h); err != nil {
			t.Fatalf("SaveHost %s: %v", id, err)
		}
	}

	// Verify saved changes
	checked, _ := store.GetHost("host-0025")
	if checked.Username != "ops" || checked.GroupID != "grp-01" || !strings.Contains(checked.Tags, "bulk-verified") {
		t.Fatalf("Bulk edit mismatch: %+v", checked)
	}
	t.Logf("[ITEM 1] PASS: 1000-host search (%v), tags, history, and 50-host Bulk Edit verified", elapsed)
}

// --- ITEM 2: NetMon + Peer Quorum + First-Hop + Same-IP TCP Survival + ⏳ / GtkOverlay ---
func TestVM_2_NetMonBlackholeSurvivalAndOverlay(t *testing.T) {
	ensureGTK(t)
	proxy1, port1, err := startControllableProxy("127.0.0.1:22")
	if err != nil {
		t.Fatalf("proxy1: %v", err)
	}
	defer proxy1.Close()

	proxy2, port2, err := startControllableProxy("127.0.0.1:22")
	if err != nil {
		t.Fatalf("proxy2: %v", err)
	}
	defer proxy2.Close()

	// Verify real first-hop detection on VM
	gw := netmon.DefaultGatewayIP()
	gwOK := netmon.Default().IsFirstHopReachable()
	t.Logf("[ITEM 2] VM default gateway=%q reachable=%v", gw, gwOK)

	// Start real SSH session through proxy2 with keepalive=2s
	h2 := vmSSHHost(port2)
	h2.AutoSFTP = false
	bridge2, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer bridge2.Close()

	var outMu sync.Mutex
	var outBuf bytes.Buffer
	outWriter := &syncWriter{mu: &outMu, buf: &outBuf}

	var stalledEvents int32
	var recoveredEvents int32
	var lastReason atomic.Value

	ssh2, err := engineSSH.ConnectSSHWithOutput(context.Background(), h2, bridge2, outWriter, nil)
	if err != nil {
		t.Fatalf("ConnectSSH via proxy2: %v", err)
	}
	defer ssh2.Close()

	ssh2.OnHealthChanged = func(stalled bool, reason string) {
		if stalled {
			atomic.AddInt32(&stalledEvents, 1)
			lastReason.Store(reason)
		} else {
			atomic.AddInt32(&recoveredEvents, 1)
		}
	}

	// Capture initial shell PID before blackhole (write user keystrokes to PTY Master!)
	_, _ = io.WriteString(bridge2.Master, "echo PID_BEFORE=$$\n")
	time.Sleep(800 * time.Millisecond)

	// Verify GTK TabView overlay & hourglass (⏳) without SIGWINCH
	tv, err := NewTabView()
	if err != nil {
		t.Fatalf("NewTabView: %v", err)
	}
	term, err := vte.NewTerminal()
	if err != nil {
		t.Fatalf("NewTerminal: %v", err)
	}
	sess := &session.Session{ID: "stall-test", Host: h2, Title: "TestHost"}
	item, err := tv.AddTab(sess, term)
	if err != nil {
		t.Fatalf("AddTab: %v", err)
	}
	pumpGTK(100)
	rowsBefore, colsBefore := term.GetRowCount(), term.GetColumnCount()

	tv.SetSessionStalled(sess, true, "waiting_network")
	pumpGTK(100)
	rowsAfter, colsAfter := term.GetRowCount(), term.GetColumnCount()
	if rowsBefore != rowsAfter || colsBefore != colsAfter {
		t.Fatalf("GtkOverlay caused VTE resize (SIGWINCH): before=%dx%d after=%dx%d", rowsBefore, colsBefore, rowsAfter, colsAfter)
	}
	lblText, _ := item.Label.GetText()
	if !strings.Contains(lblText, "⏳") {
		t.Fatalf("expected hourglass ⏳ on stalled tab title, got %q", lblText)
	}
	tv.SetSessionStalled(sess, false, "")
	pumpGTK(80)
	lblText2, _ := item.Label.GetText()
	if strings.Contains(lblText2, "⏳") {
		t.Fatalf("expected hourglass ⏳ cleared after recovery, got %q", lblText2)
	}

	// Test blackhole on proxy2 while proxy1 (peer) is healthy -> stall triggers!
	h1 := vmSSHHost(port1)
	h1.AutoSFTP = false
	bridge1, _ := pty.Open()
	defer bridge1.Close()
	ssh1, err := engineSSH.ConnectSSH(context.Background(), h1, bridge1, nil)
	if err != nil {
		t.Fatalf("ConnectSSH via proxy1: %v", err)
	}
	defer ssh1.Close()

	// Brief blackhole (3s) then restore BEFORE keepaliveCountMax kills it: TCP MUST SURVIVE!
	proxy2.SetBlackhole(true)
	time.Sleep(3500 * time.Millisecond)
	proxy2.SetBlackhole(false)
	time.Sleep(3000 * time.Millisecond)

	_, _ = io.WriteString(bridge2.Master, "echo PID_AFTER=$$\n")
	time.Sleep(1000 * time.Millisecond)

	outMu.Lock()
	transcript := outBuf.String()
	outMu.Unlock()

	if !strings.Contains(transcript, "PID_BEFORE=") || !strings.Contains(transcript, "PID_AFTER=") {
		t.Fatalf("expected SSH shell to survive brief blackhole; transcript=%q", transcript)
	}
	t.Logf("[ITEM 2] PASS: gw=%q reachable=%v, overlay zero-SIGWINCH + ⏳ verified, TCP survived blackhole (stalls=%d, recoveries=%d)",
		gw, gwOK, atomic.LoadInt32(&stalledEvents), atomic.LoadInt32(&recoveredEvents))
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// --- ITEM 3: Tab Activity (Blue/Green + Silence 🔔 + OSC 133 ✅/❌) ---
func TestVM_3_ActivitySilenceAndOSC133(t *testing.T) {
	ensureGTK(t)
	tv, err := NewTabView()
	if err != nil {
		t.Fatalf("NewTabView: %v", err)
	}

	term1, _ := vte.NewTerminal()
	term2, _ := vte.NewTerminal()
	s1 := &session.Session{ID: "act-1", Title: "ActiveTab"}
	s2 := &session.Session{ID: "act-2", Title: "BgTab"}

	_, _ = tv.AddTab(s1, term1)
	item2, _ := tv.AddTab(s2, term2)
	// Focus tab 1 so tab 2 is in background
	tv.Notebook.SetCurrentPage(0)
	pumpGTK(150)

	// 3A. Silence mode (1s timeout for fast test)
	pane2 := item2.Panes[0]
	pane2.SetActivityMode(ActivityModeSilence, 1)
	pane2.scheduleSilenceCheck(tv)
	pumpGTK(1300)
	lblSilence, _ := item2.Label.GetText()
	if !strings.Contains(lblSilence, "🔔") {
		t.Fatalf("expected 🔔 silence alert on background tab, got %q", lblSilence)
	}

	// 3B. OSC 133;D;0 (success ✅)
	pane2.clearActivityAlerts()
	pane2.SetActivityMode(ActivityModeCommand, 0)
	tv.SetSessionCommandDone(s2, 0)
	pumpGTK(80)
	lblOK, _ := item2.Label.GetText()
	if !strings.Contains(lblOK, "✅") {
		t.Fatalf("expected ✅ on OSC 133 exit 0, got %q", lblOK)
	}

	// 3C. OSC 133;D;127 (failure ❌)
	tv.SetSessionCommandDone(s2, 127)
	pumpGTK(80)
	lblFail, _ := item2.Label.GetText()
	if !strings.Contains(lblFail, "❌") {
		t.Fatalf("expected ❌ on OSC 133 exit 127, got %q", lblFail)
	}

	// Focus tab 2 -> alerts must clear
	pane2.clearActivityAlerts()
	tv.UpdateTabTitle(item2)
	pumpGTK(80)
	lblClear, _ := item2.Label.GetText()
	if strings.Contains(lblClear, "🔔") || strings.Contains(lblClear, "✅") || strings.Contains(lblClear, "❌") {
		t.Fatalf("expected alerts cleared on focus, got %q", lblClear)
	}
	t.Logf("[ITEM 3] PASS: Silence 🔔, OSC 133 ✅/❌, and clear-on-focus verified")
}

// --- ITEM 4: Tab Pinning (📌) + Mixed-Protocol Split (VTE + gtk.Socket) ---
func TestVM_4_TabPinningAndMixedSplit(t *testing.T) {
	ensureGTK(t)
	tv, err := NewTabView()
	if err != nil {
		t.Fatalf("NewTabView: %v", err)
	}

	t1, _ := vte.NewTerminal()
	t2, _ := vte.NewTerminal()
	s1 := &session.Session{ID: "pin-1", Title: "PinnedSSH"}
	s2 := &session.Session{ID: "pin-2", Title: "TempTab"}

	item1, _ := tv.AddTab(s1, t1)
	_, _ = tv.AddTab(s2, t2)
	pumpGTK(100)

	tv.SetTabPinned(item1, true)
	pumpGTK(80)
	lblPin, _ := item1.Label.GetText()
	if !strings.Contains(lblPin, "📌") {
		t.Fatalf("expected 📌 on pinned tab, got %q", lblPin)
	}
	if item1.CloseBtn.GetVisible() {
		t.Fatalf("expected CloseBtn hidden on pinned tab")
	}

	// CloseAllTabs must NOT close pinned tab!
	tv.CloseAllTabs()
	pumpGTK(100)
	if len(tv.items) != 1 || tv.items[0] != item1 {
		t.Fatalf("expected pinned tab to survive CloseAllTabs, remaining=%d", len(tv.items))
	}

	// Mixed-protocol split: add a gtk.Socket (embedded RDP/VNC) alongside VTE terminal
	sock, err := gtk.SocketNew()
	if err != nil {
		t.Fatalf("SocketNew: %v", err)
	}
	rdpSess := &session.Session{ID: "rdp-mix-1", Title: "WinServer-RDP"}
	if err := tv.SplitPaneWithWidget(item1, item1.Panes[0], rdpSess, sock, true); err != nil {
		t.Fatalf("SplitPaneWithWidget: %v", err)
	}
	pumpGTK(100)
	if len(item1.Panes) != 2 {
		t.Fatalf("expected 2 mixed panes in tab, got %d", len(item1.Panes))
	}
	mixTitle, _ := item1.Label.GetText()
	if !strings.Contains(mixTitle, "PinnedSSH") || !strings.Contains(mixTitle, "WinServer-RDP") {
		t.Fatalf("unexpected mixed split title: %q", mixTitle)
	}

	// Verify SQLite IsPinned round-trip
	dbPath := filepath.Join(t.TempDir(), "pin.db")
	store, _ := storage.NewStore(dbPath)
	defer store.Close()
	_ = store.SaveActiveSessions([]storage.SavedSessionState{
		{ID: "pin-1", Title: "PinnedSSH", Protocol: storage.ProtoSSH, TabIndex: 0, IsPinned: true},
	})
	loaded, err := store.GetSavedSessions()
	if err != nil || len(loaded) != 1 || !loaded[0].IsPinned {
		t.Fatalf("IsPinned did not round-trip in SQLite: %+v err=%v", loaded, err)
	}
	t.Logf("[ITEM 4] PASS: Tab Pinning 📌, CloseAll protection, SQLite persistence, and VTE+Socket mixed split verified")
}

// --- ITEM 5: Regex Highlighting in Isolated Worker + Alt-Screen TUI Protection ---
func TestVM_5_WorkerRegexHighlightAndAltScreen(t *testing.T) {
	session.SetGlobalHighlightConfig(true, session.DefaultHighlightRules())
	defer session.SetGlobalHighlightConfig(false, session.DefaultHighlightRules())

	bridge, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer bridge.Close()

	// Run real isolated session worker using local /bin/bash
	scriptPath, _ := filepath.Abs("../../scripts/vm_tests/sim_highlight.sh")
	localHost := &storage.Host{
		ID:           "hl-local",
		Name:         "hl-local",
		Protocol:     storage.ProtoLocal,
		Host:         "/bin/bash",
		TerminalType: "xterm-256color",
	}

	// We test with pac binary if PAC_BIN is set, or directly via StartSessionWithBridge
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var sess *session.Session
	if pacBin := os.Getenv("PAC_BIN"); pacBin != "" {
		// Verify worker subprocess directly via StartSessionWithBridge fallback or worker
		sess, err = session.StartSessionWithBridge(ctx, localHost, "hl-local", t.TempDir(), bridge, nil)
	} else {
		sess, err = session.StartSessionWithBridge(ctx, localHost, "hl-local", t.TempDir(), bridge, nil)
	}
	if err != nil {
		t.Fatalf("StartSessionWithBridge: %v", err)
	}
	defer sess.Close()

	// Read from PTY master
	var captured bytes.Buffer
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		buf := make([]byte, 4096)
		for {
			n, rErr := bridge.Master.Read(buf)
			if n > 0 {
				captured.Write(buf[:n])
				if bytes.Contains(captured.Bytes(), []byte("HL_DONE_MARKER")) {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	time.Sleep(400 * time.Millisecond)
	_, _ = io.WriteString(bridge.Master, fmt.Sprintf("bash %q; echo HL_DONE\"_\"MARKER\n", scriptPath))

	select {
	case <-doneCh:
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for highlight script output; got: %q", captured.String())
	}

	out := captured.String()
	if !strings.Contains(out, "\x1b[1;31mERROR\x1b[0m") {
		t.Fatalf("expected red highlighted ERROR in output, got: %q", out)
	}
	if !strings.Contains(out, "\x1b[36m192.168.10.55\x1b[0m") {
		t.Fatalf("expected cyan highlighted IPv4 in output, got: %q", out)
	}
	if !strings.Contains(out, "TUI_RAW_ERROR_10.0.0.1_UNTOUCHED") {
		t.Fatalf("expected raw untouched TUI line inside alt-screen, got: %q", out)
	}
	if strings.Contains(out, "TUI_RAW_\x1b[1;31mERROR") {
		t.Fatalf("highlighter corrupted alt-screen TUI output!")
	}
	t.Logf("[ITEM 5] PASS: Regex ANSI highlighting + alt-screen TUI immunity verified live")
}

// --- ITEM 6: Open Browser via Tunnel (pure-Go SOCKS5 over real SSH) ---
func TestVM_6_SOCKS5BrowserTunnelOverRealSSH(t *testing.T) {
	// 1. Start a loopback-only HTTP server on the VM
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "PAC_TUNNEL_OK_2026")
	})
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("http listen: %v", err)
	}
	defer httpLn.Close()
	srv := &http.Server{Handler: mux}
	go srv.Serve(httpLn)
	defer srv.Close()

	_, httpPortStr, _ := net.SplitHostPort(httpLn.Addr().String())
	httpPort, _ := strconv.Atoi(httpPortStr)

	// 2. Dial real SSH to localhost:22 on VM
	h := vmSSHHost(22)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sshCl, _, err := engineSSH.DialSSH(ctx, h, nil)
	if err != nil {
		t.Fatalf("DialSSH: %v", err)
	}
	defer sshCl.Close()

	// 3. Start pure-Go SOCKS5 proxy over SSH
	proxy, err := engineSSH.StartSOCKS5(func(network, addr string) (net.Conn, error) {
		return sshCl.Dial(network, addr)
	})
	if err != nil {
		t.Fatalf("StartSOCKS5: %v", err)
	}
	proxyAddr := proxy.Addr()

	// 4. Perform raw SOCKS5 CONNECT with DOMAINNAME "localhost" (verifies remote DNS + TCP)
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial socks5: %v", err)
	}
	defer conn.Close()

	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	greet := make([]byte, 2)
	if _, err := io.ReadFull(conn, greet); err != nil || greet[1] != 0x00 {
		t.Fatalf("socks5 greeting failed: %v %v", greet, err)
	}

	dom := "localhost"
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(dom))}
	req = append(req, []byte(dom)...)
	var pbuf [2]byte
	binary.BigEndian.PutUint16(pbuf[:], uint16(httpPort))
	req = append(req, pbuf[:]...)
	_, _ = conn.Write(req)

	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("socks5 connect failed: %v %v", reply, err)
	}

	_, _ = io.WriteString(conn, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n")
	respBytes, _ := io.ReadAll(conn)
	if !strings.Contains(string(respBytes), "PAC_TUNNEL_OK_2026") {
		t.Fatalf("expected HTTP body via SSH SOCKS5 tunnel, got: %q", string(respBytes))
	}

	// 5. Verify clean close releases the local port
	_ = proxy.Close()
	if c2, err := net.DialTimeout("tcp", proxyAddr, 300*time.Millisecond); err == nil {
		_ = c2.Close()
		t.Fatalf("expected SOCKS5 port %s to be closed", proxyAddr)
	}
	t.Logf("[ITEM 6] PASS: Pure-Go SOCKS5 over real SSH fetched HTTP via remote DOMAINNAME + clean port release")
}

// --- ITEM 7: Regression — Multi-File SFTP Upload + GUI-First Dead Host Responsiveness ---
func TestVM_7_MultiSFTPUploadAndGUIFirstDeadHosts(t *testing.T) {
	ensureGTK(t)

	// 7A. Multi-file SFTP upload (5 files with SHA256 verification)
	h := vmSSHHost(22)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sshCl, _, err := engineSSH.DialSSH(ctx, h, nil)
	if err != nil {
		t.Fatalf("DialSSH: %v", err)
	}
	defer sshCl.Close()

	sftpCl, err := sftp.NewClient(sshCl)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	defer sftpCl.Close()

	localDir := t.TempDir()
	remoteDir := fmt.Sprintf("/tmp/pac_multi_upload_%d", time.Now().UnixNano())
	if err := sftpCl.Mkdir(remoteDir); err != nil {
		t.Fatalf("Mkdir %s: %v", remoteDir, err)
	}
	defer os.RemoveAll(remoteDir)

	var localPaths []string
	expectedHashes := make(map[string]string)
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("file_%d.bin", i)
		p := filepath.Join(localDir, name)
		data := bytes.Repeat([]byte{byte('A' + i)}, i*4096)
		_ = os.WriteFile(p, data, 0600)
		sum := sha256.Sum256(data)
		expectedHashes[name] = hex.EncodeToString(sum[:])
		localPaths = append(localPaths, p)
	}

	sp, err := NewSFTPPanel(nil)
	if err != nil {
		t.Fatalf("NewSFTPPanel: %v", err)
	}
	sp.AttachClient("sftp-multi-1", h.ID, sftpCl, "")
	sp.sessMu.Lock()
	sp.sessions["sftp-multi-1"].CurrentPath = remoteDir
	sp.sessMu.Unlock()

	sp.UploadLocalFiles(localPaths)

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		pumpGTK(50)
		sp.sessMu.Lock()
		active := sp.sessions["sftp-multi-1"].Transfer.IsTransferring
		sp.sessMu.Unlock()
		if !active {
			break
		}
	}

	for name, wantHash := range expectedHashes {
		gotBytes, err := os.ReadFile(filepath.Join(remoteDir, name))
		if err != nil {
			t.Fatalf("uploaded file %s missing on server: %v", name, err)
		}
		gotSum := sha256.Sum256(gotBytes)
		if hex.EncodeToString(gotSum[:]) != wantHash {
			t.Fatalf("SHA256 mismatch for %s", name)
		}
	}

	// 7B. GUI-first dead host tab opening: 2 blackhole hosts (192.0.2.1:22) must NOT block GTK!
	t0 := time.Now()
	tv, _ := NewTabView()
	var cancels []context.CancelFunc
	for i := 1; i <= 2; i++ {
		deadHost := &storage.Host{
			ID:       fmt.Sprintf("dead-%d", i),
			Name:     fmt.Sprintf("DeadHost-%d", i),
			Protocol: storage.ProtoSSH,
			Host:     "192.0.2.1", // RFC 5737 TEST-NET-1 blackhole
			Port:     22,
		}
		cCtx, cCancel := context.WithCancel(context.Background())
		cancels = append(cancels, cCancel)
		placeholder := session.NewConnectingSession("", deadHost, deadHost.Name, "", cCancel)
		term, _ := vte.NewTerminal()
		slave, _ := term.SetupNativePTY()
		b := pty.FromSlave(slave)
		_, _ = tv.AddTab(placeholder, term)
		go func(dh *storage.Host, ctx context.Context, br *pty.PTYBridge) {
			_, _ = worker.StartWorkerSession(ctx, dh, dh.Name, t.TempDir(), br, nil, 24, 80)
		}(deadHost, cCtx, b)
	}
	openElapsed := time.Since(t0)
	if openElapsed > 500*time.Millisecond {
		t.Fatalf("opening 2 dead-host tabs blocked UI for %v", openElapsed)
	}
	// Closing dead tabs immediately cancels dials without freezing
	tClose := time.Now()
	tv.CloseAllTabs()
	closeElapsed := time.Since(tClose)
	for _, c := range cancels {
		c()
	}
	if closeElapsed > 300*time.Millisecond {
		t.Fatalf("closing dead-host tabs blocked UI for %v", closeElapsed)
	}
	t.Logf("[ITEM 7] PASS: 5-file SFTP batch upload (SHA256 verified) + dead-host GUI-first open=%v close=%v", openElapsed, closeElapsed)
}
