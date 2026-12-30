package ssh

import (
	"context"
	"log"
	"strings"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/darakcheeff/pac/internal/engine/cloudflare"
	"github.com/darakcheeff/pac/internal/engine/keepassxc"
	"github.com/darakcheeff/pac/internal/engine/netmon"
	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/storage"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// SSHSession encapsulates an active SSH connection, channels, and PTY
type SSHSession struct {
	client            *ssh.Client
	session           *ssh.Session
	ptyBridge         *pty.PTYBridge
	forwardManager    *ForwardManager
	ctx               context.Context
	cancel            context.CancelFunc
	mu                sync.Mutex
	closed            bool
	keepAliveInterval time.Duration
	keepAliveCountMax int
	isROSSSH          bool
	localIP           string
	remoteHost        string
	sessionID         string
	OnExit            func(err error)
	OnHealthChanged   func(stalled bool, reason string)
}

// ConnectSSH establishes SSH connection based on host profile
func ConnectSSH(ctx context.Context, host *storage.Host, bridge *pty.PTYBridge, jumpClient *ssh.Client) (*SSHSession, error) {
	return ConnectSSHWithOutput(ctx, host, bridge, bridge.Slave, jumpClient)
}

// DialSSH establishes and authenticates an SSH connection based on the host configuration
func DialSSH(ctx context.Context, host *storage.Host, jumpClient *ssh.Client) (*ssh.Client, agent.ExtendedAgent, error) {
	authMethods := []ssh.AuthMethod{}
	var agentClient agent.ExtendedAgent

	effectiveUser := host.Username
	effectivePass := host.Password

	// 0. KeePassXC Browser Protocol lookup (if enabled for this host)
	if host.UseKeePassXC {
		assoc := keepassxc.GetRuntimeAssociation()
		if kUser, kPass, kErr := keepassxc.LookupHostCredentials(assoc, host); kErr == nil {
			if kUser != "" && effectiveUser == "" {
				effectiveUser = kUser
			}
			if kPass != "" {
				effectivePass = kPass
			}
			log.Printf("[SSH] Loaded credentials from KeePassXC for %s (user=%s)", host.Name, effectiveUser)
		} else {
			log.Printf("[SSH] KeePassXC lookup failed for %s: %v", host.Name, kErr)
		}
	}

	// 1. Private Key (explicit file) — always tried FIRST when specified,
	//    so it takes priority over any SSH agent keys.
	if host.KeyPath != "" {
		keyPath := host.KeyPath
		// Expand ~ to home dir
		if strings.HasPrefix(keyPath, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				keyPath = filepath.Join(home, keyPath[2:])
			}
		}
		if strings.HasSuffix(keyPath, ".pub") {
			privCandidate := strings.TrimSuffix(keyPath, ".pub")
			if _, err := os.Stat(privCandidate); err == nil {
				keyPath = privCandidate
			}
		}
		keyBytes, err := os.ReadFile(keyPath)
		if err == nil {
			var signer ssh.Signer
			passphrase := host.KeyPass
			if passphrase == "" && host.AuthMethod == storage.AuthKey && host.Password != "" {
				passphrase = host.Password
			}
			if passphrase != "" {
				signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(passphrase))
			} else {
				signer, err = ssh.ParsePrivateKey(keyBytes)
			}
			if err == nil {
				log.Printf("[SSH] Using private key: %s (type: %s)", keyPath, signer.PublicKey().Type())
				authMethods = append(authMethods, ssh.PublicKeys(signer))
			} else {
				log.Printf("[SSH] Failed to parse private key %s: %v", keyPath, err)
			}
		} else {
			log.Printf("[SSH] Failed to read private key %s: %v", keyPath, err)
		}
	}

	// 2. SSH Agent (with KeePassXC / OpenSSH agent socket autodetection and optional SHA-256 key pinning)
	//    Added AFTER explicit key so it doesn't exhaust server's MaxAuthTries first.
	if sock := getSSHAgentSocket(); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			agentClient = agent.NewClient(conn)
			authMethods = append(authMethods, ssh.PublicKeysCallback(PinnedAgentSigners(agentClient, host.SSHAgentKeyFingerprint)))
		}
	}

	// 3. Password
	if effectivePass != "" {
		authMethods = append(authMethods, ssh.Password(effectivePass))
		// Also add keyboard-interactive fallback
		authMethods = append(authMethods, ssh.KeyboardInteractive(
			func(user, instruction string, questions []string, echos []bool) (answers []string, err error) {
				answers = make([]string, len(questions))
				for i := range questions {
					answers[i] = effectivePass
				}
				return answers, nil
			},
		))
	}

	if len(authMethods) == 0 {
		return nil, nil, errors.New("no authentication methods available")
	}

	config := &ssh.ClientConfig{
		User:            effectiveUser,
		Auth:            authMethods,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	targetAddr := fmt.Sprintf("%s:%d", host.Host, host.Port)

	keepAliveSec := host.SSHKeepAliveInterval
	if keepAliveSec == 0 {
		keepAliveSec = 15
	}
	keepAliveDur := time.Duration(keepAliveSec) * time.Second
	if keepAliveSec < 0 {
		keepAliveDur = 0 // disabled
	}

	var conn net.Conn
	if jumpClient != nil {
		// Tunnel via bastion / jump host
		var err error
		conn, err = jumpClient.Dial("tcp", targetAddr)
		if err != nil {
			return nil, nil, fmt.Errorf("jump host dial failed: %w", err)
		}
	} else if host.CloudflareEnabled {
		// Tunnel via built-in Cloudflare Tunnel (WebSocket) client
		var err error
		conn, err = cloudflare.Dial(ctx, cloudflare.Config{
			Hostname:           host.Host,
			AccessClientID:     host.CloudflareAccessID,
			AccessClientSecret: host.CloudflareAccessSecret,
			DialTimeout:        15 * time.Second,
			KeepAliveInterval:  30 * time.Second,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("cloudflare tunnel dial failed: %w", err)
		}
	} else {
		// Direct dial with TCP keepalive
		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: keepAliveDur,
		}
		var err error
		conn, err = dialer.DialContext(ctx, "tcp", targetAddr)
		if err != nil {
			return nil, nil, fmt.Errorf("ssh dial failed: %w", err)
		}
	}

	ncc, chans, reqs, err := ssh.NewClientConn(conn, targetAddr, config)
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("ssh client handshake failed: %w", err)
	}
	client := ssh.NewClient(ncc, chans, reqs)
	return client, agentClient, nil
}

// ConnectSSHWithOutput establishes SSH connection and routes stdout/stderr to outputWriter
func ConnectSSHWithOutput(ctx context.Context, host *storage.Host, bridge *pty.PTYBridge, outputWriter io.Writer, jumpClient *ssh.Client) (*SSHSession, error) {
	client, agentClient, err := DialSSH(ctx, host, jumpClient)
	if err != nil {
		return nil, err
	}

	session, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("failed to open ssh session: %w", err)
	}

	// Setup Terminal Modes
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,     // enable echoing
		ssh.TTY_OP_ISPEED: 115200,
		ssh.TTY_OP_OSPEED: 115200,
	}

	termType := host.TerminalType
	if termType == "" {
		termType = "xterm-256color"
	}

	size, _ := bridge.GetSize()
	if err := session.RequestPty(termType, int(size.Rows), int(size.Cols), modes); err != nil {
		session.Close()
		client.Close()
		return nil, fmt.Errorf("pty request failed: %w", err)
	}

	// X11 Forwarding if enabled or if local host connection
	isLocal := host.Host == "127.0.0.1" || host.Host == "localhost" || host.Host == "::1"
	if host.X11Forwarding || isLocal {
		if err := SetupX11Forwarding(client, session); err != nil {
			log.Printf("[SSH] Warning: failed to setup X11 forwarding for %s: %v", host.Name, err)
		} else {
			log.Printf("[SSH] X11 forwarding active for %s", host.Name)
		}
	}

	// SSH Agent Forwarding (explicit opt-in per host so untrusted servers never receive agent socket unexpectedly)
	if agentClient != nil && host.SSHAgentForwarding {
		_ = agent.ForwardToAgent(client, agentClient)
		_ = agent.RequestAgentForwarding(session)
	}

	// Connect pipes: user typing from bridge.Slave -> SSH stdin
	session.Stdin = bridge.Slave
	if outputWriter != nil {
		session.Stdout = outputWriter
		session.Stderr = outputWriter
	} else {
		session.Stdout = bridge.Slave
		session.Stderr = bridge.Slave
	}

	if err := session.Shell(); err != nil {
		session.Close()
		client.Close()
		return nil, fmt.Errorf("failed to start shell: %w", err)
	}

	// Start Port Forwardings
	fwdMgr := NewForwardManager(client)
	if len(host.PortForwards) > 0 {
		if err := fwdMgr.StartForwardings(host.PortForwards); err != nil {
			log.Printf("[SSH] Warning: port forwarding failed for host %s: %v", host.Name, err)
		}
	}

	keepAliveSec := host.SSHKeepAliveInterval
	if keepAliveSec == 0 {
		keepAliveSec = 15
	}
	keepAliveMax := host.SSHKeepAliveCountMax
	if keepAliveMax == 0 {
		keepAliveMax = 3
	}
	keepAliveDur := time.Duration(keepAliveSec) * time.Second
	if keepAliveSec < 0 {
		keepAliveDur = 0 // disabled
	}

	serverVer := string(client.ServerVersion())
	isROSSSH := strings.Contains(strings.ToUpper(serverVer), "ROSSSH")
	if isROSSSH {
		log.Printf("[SSH] Detected MikroTik RouterOS (%s); skipping application-level keepalive to avoid SSH_MSG_UNIMPLEMENTED disconnects (TCP keepalive is active)", serverVer)
	}

	localIP := ""
	if la := client.LocalAddr(); la != nil {
		if h, _, err := net.SplitHostPort(la.String()); err == nil {
			localIP = h
		} else {
			localIP = la.String()
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	s := &SSHSession{
		client:            client,
		session:           session,
		ptyBridge:         bridge,
		forwardManager:    fwdMgr,
		ctx:               ctx,
		cancel:            cancel,
		keepAliveInterval: keepAliveDur,
		keepAliveCountMax: keepAliveMax,
		isROSSSH:          isROSSSH,
		localIP:           localIP,
		remoteHost:        host.Host,
		sessionID:         fmt.Sprintf("ssh-%d", time.Now().UnixNano()),
	}
	netmon.Default().ReportHealthy(s.sessionID, s.remoteHost)

	// Monitor remote session exit
	go func() {
		waitErr := session.Wait()
		s.mu.Lock()
		wasClosed := s.closed
		s.closed = true
		s.mu.Unlock()
		if waitErr != nil {
			log.Printf("[SSH] Remote session exited for %s: %v", host.Name, waitErr)
		} else {
			log.Printf("[SSH] Remote session closed cleanly for %s", host.Name)
		}
		if !wasClosed && s.OnExit != nil {
			s.OnExit(waitErr)
		}
	}()

	// Start KeepAlive loop if interval > 0 and server is not ROSSSH
	if keepAliveDur > 0 && !isROSSSH {
		go s.keepAliveLoop()
	}

	return s, nil
}

// IsROSSSH reports whether the remote SSH server is MikroTik RouterOS (ROSSSH)
func (s *SSHSession) IsROSSSH() bool {
	return s.isROSSSH
}

// WindowChange sends terminal resize signal to remote host
func (s *SSHSession) WindowChange(rows, cols int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.session == nil {
		return nil
	}

	return s.session.WindowChange(rows, cols)
}

// Client returns the underlying ssh.Client (useful for SFTP subsystem)
func (s *SSHSession) Client() *ssh.Client {
	return s.client
}

// Wait waits for the remote session to exit
func (s *SSHSession) Wait() error {
	if s.session == nil {
		return nil
	}
	return s.session.Wait()
}

// Close closes session, forwards, and underlying client
func (s *SSHSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.cancel
	fwdMgr := s.forwardManager
	sess := s.session
	client := s.client
	s.mu.Unlock()

	cancel()
	netmon.Default().RemoveSession(s.sessionID)
	if fwdMgr != nil {
		fwdMgr.Close()
	}
	if sess != nil {
		_ = sess.Close()
	}
	if client != nil {
		_ = client.Close()
	}
	return nil
}

func (s *SSHSession) keepAliveLoop() {
	if s.keepAliveInterval <= 0 {
		return
	}
	ticker := time.NewTicker(s.keepAliveInterval)
	defer ticker.Stop()

	kaTimeout := s.keepAliveInterval
	if kaTimeout < 5*time.Second {
		kaTimeout = 5 * time.Second
	}
	if kaTimeout > 15*time.Second {
		kaTimeout = 15 * time.Second
	}

	missed := 0
	wasStalled := false
	notifyHealth := func(stalled bool, reason string) {
		s.mu.Lock()
		cb := s.OnHealthChanged
		s.mu.Unlock()
		if cb != nil {
			cb(stalled, reason)
		}
	}

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			if s.closed || s.client == nil {
				s.mu.Unlock()
				return
			}
			client := s.client
			s.mu.Unlock()

			// Send SSH keepalive request with a bounded timeout so blackholed networks
			// don't hang SendRequest until OS TCP retransmission timeout (~15 min).
			errCh := make(chan error, 1)
			go func(cl *ssh.Client) {
				_, _, err := cl.SendRequest("keepalive@openssh.com", true, nil)
				errCh <- err
			}(client)

			var err error
			timer := time.NewTimer(kaTimeout)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return
			case err = <-errCh:
				timer.Stop()
			case <-timer.C:
				err = fmt.Errorf("keepalive timeout after %v", kaTimeout)
			}

			if err != nil {
				netmon.Default().ReportStalled(s.sessionID, s.remoteHost)
				netState := netmon.Default().EvaluateForSession(s.sessionID, s.localIP, s.remoteHost)

				switch netState {
				case netmon.StateWaitingNetwork:
					// Local link or first-hop gateway is down: preserve TCP socket so
					// session survives seamlessly if network returns with the same IP.
					if !wasStalled {
						log.Printf("[SSH] Network/first-hop unavailable for %s; pausing keepalive drop to preserve TCP session", s.remoteHost)
					}
					wasStalled = true
					notifyHealth(true, "waiting_network")

				case netmon.StateLocalIPChanged:
					log.Printf("[SSH] Local IP %s changed for %s; closing stale TCP session", s.localIP, s.remoteHost)
					wasStalled = true
					notifyHealth(true, "ip_changed")
					_ = s.Close()
					return

				default:
					missed++
					wasStalled = true
					notifyHealth(true, "host_unresponsive")
					log.Printf("[SSH] Keepalive missed (%d/%d) for %s: %v", missed, s.keepAliveCountMax, s.remoteHost, err)
					if s.keepAliveCountMax > 0 && missed >= s.keepAliveCountMax {
						log.Printf("[SSH] Keepalive max missed reached (%d), closing session", missed)
						_ = s.Close()
						return
					}
				}
			} else {
				missed = 0
				netmon.Default().ReportHealthy(s.sessionID, s.remoteHost)
				if wasStalled {
					wasStalled = false
					log.Printf("[SSH] Connection recovered for %s without reconnect", s.remoteHost)
					notifyHealth(false, "")
				}
			}
		}
	}
}

// getSSHAgentSocket returns the active SSH agent socket path, looking up env and common fallback paths
func getSSHAgentSocket() string {
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if fi, err := os.Stat(sock); err == nil && (fi.Mode()&os.ModeSocket != 0) {
			return sock
		}
	}

	uid := os.Getuid()
	candidates := []string{
		fmt.Sprintf("/run/user/%d/openssh_agent", uid),
		fmt.Sprintf("/run/user/%d/ssh-agent.socket", uid),
		fmt.Sprintf("/run/user/%d/keyring/ssh", uid),
		fmt.Sprintf("/run/user/%d/gnupg/S.gpg-agent.ssh", uid),
	}

	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".cache", "keepassxc", "ssh-agent.socket"),
			filepath.Join(home, ".1password", "agent.sock"),
		)
	}

	for _, path := range candidates {
		if fi, err := os.Stat(path); err == nil && (fi.Mode()&os.ModeSocket != 0) {
			return path
		}
	}
	return ""
}
