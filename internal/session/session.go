package session

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"github.com/darakcheeff/pac/internal/engine/local"
	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/engine/rdp"
	"github.com/darakcheeff/pac/internal/engine/serial"
	"github.com/darakcheeff/pac/internal/engine/sftp"
	"github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/engine/telnet"
	"github.com/darakcheeff/pac/internal/engine/vnc"
	"github.com/darakcheeff/pac/internal/storage"
	cryptoSsh "golang.org/x/crypto/ssh"
)

// GlobalClipboardHandler handles OSC 52 clipboard write events across sessions
var GlobalClipboardHandler func(target, text string)

// StreamSplitter splits output stream to PTY Slave, Logger, RingBuffer, DirectoryTracker, OSC 52, OSC 133, and Highlight rules
type StreamSplitter struct {
	slave   io.Writer
	logger  *SessionLogger
	tracker *sftp.DirectoryTracker
	sess    *Session
	osc52   *OSC52Parser
	osc133  *OSC133Parser
}

func (w *StreamSplitter) Write(p []byte) (n int, err error) {
	if w.osc52 != nil {
		w.osc52.Feed(p)
	}
	if w.osc133 != nil {
		w.osc133.Feed(p)
	}
	if w.logger != nil {
		_, _ = w.logger.Write(p)
	}
	if w.tracker != nil {
		w.tracker.FeedBytes(p)
	}
	outBytes := p
	if w.sess != nil {
		w.sess.writeRecording(p)
		if bytes.Contains(p, []byte("\x1b[?1004h")) {
			w.sess.SetFocusTracking(true)
		} else if bytes.Contains(p, []byte("\x1b[?1004l")) {
			w.sess.SetFocusTracking(false)
		}
		w.sess.appendScrollback(p)
		if hl := w.sess.getHighlighter(); hl != nil {
			outBytes = hl.Process(p)
		}
	}
	if w.slave != nil {
		_, err = w.slave.Write(outBytes)
		n = len(p)
	} else {
		n = len(p)
	}
	return n, err
}

// Session represents an active terminal connection
type Session struct {
	ID         string
	Host       *storage.Host
	Title      string
	Notes      string // Tab-specific note content
	PTY        *pty.PTYBridge
	Logger     *SessionLogger
	SFTPClient *sftp.Client
	Tracker    *sftp.DirectoryTracker
	Splitter   *StreamSplitter

	// Underlying session drivers
	SSHSession    *ssh.SSHSession
	TelnetSession *telnet.TelnetSession
	SerialSession *serial.SerialSession
	LocalSession  *local.LocalSession
	RDPSession    *rdp.RDPSession
	VNCSession    *vnc.VNCSession
	Worker        WorkerHandle

	OnExit             func(err error)
	OnDirectoryChanged func(path string)
	OnSFTPReady        func(client *sftp.Client)
	OnHealthChanged    func(stalled bool, reason string)
	OnCommandFinished  func(exitCode int)

	// Ring buffer for scrollback history and global search
	scrollback   []byte
	scrollbackMu sync.RWMutex

	// Focus tracking mode requested by remote TUI (DECSET 1004)
	focusTracking bool
	focusMu       sync.RWMutex

	// Optional asciinema v2 (.cast) session recorder
	recorder         *AsciinemaRecorder
	workerRecording  bool
	workerRecordPath string
	recorderMu       sync.Mutex

	// Optional regex output highlighter (auto-paused in alt-screen TUIs)
	highlighter *Highlighter
	highlightMu sync.RWMutex

	lastRows  int
	lastCols  int
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	closed    bool
	StartedAt time.Time
}

// NewConnectingSession creates a lightweight placeholder session displayed immediately
// in the UI while a background connection is being established.
func NewConnectingSession(id string, host *storage.Host, title, notes string, cancel context.CancelFunc) *Session {
	if id == "" {
		id = fmt.Sprintf("sess-%d", time.Now().UnixNano())
	}
	if title == "" && host != nil {
		title = host.Name
	}
	return &Session{
		ID:        id,
		Host:      host,
		Title:     title,
		Notes:     notes,
		cancel:    cancel,
		StartedAt: time.Now(),
	}
}

// SetFocusTracking records whether the remote application enabled DECSET 1004 focus tracking
func (s *Session) SetFocusTracking(enabled bool) {
	if s == nil {
		return
	}
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.focusTracking = enabled
}

// IsFocusTracking reports whether the remote application enabled DECSET 1004 focus tracking
func (s *Session) IsFocusTracking() bool {
	if s == nil {
		return false
	}
	s.focusMu.RLock()
	defer s.focusMu.RUnlock()
	return s.focusTracking
}

// GetSFTPClient returns the active, open SFTP client or nil if closed/unavailable.
func (s *Session) GetSFTPClient() *sftp.Client {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.SFTPClient == nil || s.SFTPClient.IsClosed() {
		return nil
	}
	return s.SFTPClient
}

// SetOnSFTPReady registers the callback invoked when SFTP becomes ready.
// If the SFTP client is already open, invokes cb immediately outside s.mu.
func (s *Session) SetOnSFTPReady(cb func(*sftp.Client)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.OnSFTPReady = cb
	var readyClient *sftp.Client
	if !s.closed && s.SFTPClient != nil && !s.SFTPClient.IsClosed() {
		readyClient = s.SFTPClient
	}
	s.mu.Unlock()
	if readyClient != nil && cb != nil {
		cb(readyClient)
	}
}

// AttachSFTPClient stores an initialized SFTP client and invokes OnSFTPReady outside s.mu.
func (s *Session) AttachSFTPClient(cl *sftp.Client) {
	if s == nil || cl == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = cl.Close()
		return
	}
	s.SFTPClient = cl
	if s.Tracker != nil {
		s.Tracker.SetHomeDir(cl.CurrentDir())
	}
	cb := s.OnSFTPReady
	s.mu.Unlock()
	if cb != nil {
		cb(cl)
	}
}

// StartSession connects to host and attaches PTY and logging
func StartSession(ctx context.Context, host *storage.Host, title string, defaultLogsDir string) (*Session, error) {
	return StartSessionWithJump(ctx, host, title, defaultLogsDir, nil)
}

// StartSessionWithJump connects to host with optional Jump Bastion SSH client
func StartSessionWithJump(ctx context.Context, host *storage.Host, title string, defaultLogsDir string, jumpClient *cryptoSsh.Client) (*Session, error) {
	bridge, err := pty.Open()
	if err != nil {
		return nil, fmt.Errorf("failed to allocate pty: %w", err)
	}
	return StartSessionWithBridge(ctx, host, title, defaultLogsDir, bridge, jumpClient)
}

// StartSessionWithBridge connects to host using an existing PTYBridge (e.g. from VTE Native PTY)
func StartSessionWithBridge(ctx context.Context, host *storage.Host, title string, defaultLogsDir string, bridge *pty.PTYBridge, jumpClient *cryptoSsh.Client) (*Session, error) {
	if bridge == nil {
		return nil, fmt.Errorf("pty bridge is nil")
	}
	logger, _ := NewSessionLogger(host, defaultLogsDir)

	ctx, cancel := context.WithCancel(ctx)
	sess := &Session{
		ID:        fmt.Sprintf("sess-%d", time.Now().UnixNano()),
		Host:      host,
		Title:     title,
		Notes:     host.Notes,
		PTY:       bridge,
		Logger:    logger,
		ctx:       ctx,
		cancel:    cancel,
		StartedAt: time.Now(),
	}

	if sess.Title == "" {
		sess.Title = host.Name
	}

	if hlEnabled, hlRules := GetGlobalHighlightConfig(); hlEnabled && len(hlRules) > 0 {
		sess.SetHighlightConfig(hlEnabled, hlRules)
	}

	// Setup Directory Tracker
	sess.Tracker = sftp.NewDirectoryTracker(func(path string) {
		go func() {
			sess.mu.Lock()
			client := sess.SFTPClient
			cb := sess.OnDirectoryChanged
			sess.mu.Unlock()

			if client != nil {
				client.SetCurrentDir(path)
			}
			if cb != nil {
				cb(path)
			}
		}()
	})

	sess.Splitter = &StreamSplitter{
		slave:   bridge.Slave,
		logger:  logger,
		tracker: sess.Tracker,
		sess:    sess,
		osc52: NewOSC52Parser(func(target, text string) {
			if GlobalClipboardHandler != nil {
				GlobalClipboardHandler(target, text)
			}
		}),
		osc133: NewOSC133Parser(func(exitCode int) {
			if sess.OnCommandFinished != nil {
				sess.OnCommandFinished(exitCode)
			}
		}),
	}

	// Start protocol driver
	switch host.Protocol {
	case storage.ProtoSSH:
		sshSess, err := ssh.ConnectSSHWithOutput(ctx, host, bridge, sess.Splitter, jumpClient)
		if err != nil {
			bridge.Close()
			if logger != nil {
				logger.Close()
			}
			return nil, err
		}
		sess.SSHSession = sshSess
		sshSess.OnExit = func(exitErr error) {
			if sess.OnExit != nil {
				sess.OnExit(exitErr)
			}
		}
		sshSess.OnHealthChanged = func(stalled bool, reason string) {
			if sess.OnHealthChanged != nil {
				sess.OnHealthChanged(stalled, reason)
			}
		}

		// Dedicated SFTP subsystem connection (isolated so SFTP failures never drop the terminal shell)
		if host.AutoSFTP {
			go func() {
				dialSFTPSSH := func() (*cryptoSsh.Client, error) {
					sftpCtx, sftpCancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer sftpCancel()
					cl, _, err := ssh.DialSSH(sftpCtx, host, jumpClient)
					return cl, err
				}

				sftpSSHClient, sftpErr := dialSFTPSSH()
				if sftpErr != nil {
					log.Printf("[SFTP] Dedicated SSH connection failed for %s: %v", host.Name, sftpErr)
					return
				}
				sftpCl, err := sftp.NewClient(sftpSSHClient)
				if err != nil {
					log.Printf("[SFTP] SFTP subsystem unavailable for %s: %v", host.Name, err)
					_ = sftpSSHClient.Close()
					return
				}
				sftpCl.SetReconnectDialer(dialSFTPSSH)

				keepAliveSec := host.SSHKeepAliveInterval
				if keepAliveSec == 0 {
					keepAliveSec = 15
				}
				if keepAliveSec > 0 && !sshSess.IsROSSSH() {
					sftpCl.StartKeepAlive(time.Duration(keepAliveSec) * time.Second)
				}
				log.Printf("[SFTP] Dedicated SFTP client established for %s (cwd: %s)", host.Name, sftpCl.CurrentDir())
				sess.mu.Lock()
				if sess.closed {
					sess.mu.Unlock()
					_ = sftpCl.Close()
					return
				}
				sess.SFTPClient = sftpCl
				sess.Tracker.SetHomeDir(sftpCl.CurrentDir())
				cb := sess.OnSFTPReady
				sess.mu.Unlock()

				if cb != nil {
					cb(sftpCl)
				}
			}()
		}

	case storage.ProtoTelnet:
		tSess, err := telnet.ConnectTelnet(ctx, host, bridge, jumpClient)
		if err != nil {
			bridge.Close()
			return nil, err
		}
		sess.TelnetSession = tSess
		tSess.OnExit = func(exitErr error) {
			if sess.OnExit != nil {
				sess.OnExit(exitErr)
			}
		}

	case storage.ProtoSerial:
		sSess, err := serial.ConnectSerial(ctx, host, bridge, sess.Splitter)
		if err != nil {
			bridge.Close()
			return nil, err
		}
		sess.SerialSession = sSess
		sSess.OnExit = func(exitErr error) {
			if sess.OnExit != nil {
				sess.OnExit(exitErr)
			}
		}

	case storage.ProtoLocal:
		lSess, err := local.StartLocalShellWithOutput(ctx, host, bridge, sess.Splitter)
		if err != nil {
			bridge.Close()
			return nil, err
		}
		sess.LocalSession = lSess
		initialDir := lSess.CurrentDir()
		if initialDir == "" {
			initialDir, _ = os.UserHomeDir()
		}
		sess.SFTPClient = sftp.NewLocalClient(initialDir)
		sess.Tracker.SetHomeDir(initialDir)
		lSess.OnExit = func(exitErr error) {
			if sess.OnExit != nil {
				sess.OnExit(exitErr)
			}
		}
	}

	return sess, nil
}

// Resize updates PTY window dimensions and propagates SIGWINCH / WindowChange to remote server non-blockingly
func (s *Session) Resize(rows, cols int) {
	if rows <= 0 || cols <= 0 {
		return
	}

	s.mu.Lock()
	if s.closed || (s.lastRows == rows && s.lastCols == cols) {
		s.mu.Unlock()
		return
	}
	s.lastRows = rows
	s.lastCols = cols
	s.mu.Unlock()

	if s.PTY != nil {
		_ = s.PTY.SetSize(pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	}
	if s.Worker != nil {
		go func(w WorkerHandle, r, c int) {
			_ = w.Resize(r, c)
		}(s.Worker, rows, cols)
		return
	}
	if s.SSHSession != nil {
		go func(r, c int) {
			_ = s.SSHSession.WindowChange(r, c)
		}(rows, cols)
	}
	if s.LocalSession != nil {
		s.LocalSession.Resize(rows, cols)
	}
	s.recorderMu.Lock()
	rec := s.recorder
	s.recorderMu.Unlock()
	if rec != nil {
		rec.WriteResize(cols, rows)
	}
}

// StartRecording starts recording terminal output into an asciinema v2 (.cast) file.
func (s *Session) StartRecording(dir string, cols, rows int) (string, error) {
	if s == nil {
		return "", fmt.Errorf("session is nil")
	}
	if s.Worker != nil {
		if err := s.Worker.StartRecording(dir, cols, rows); err != nil {
			return "", err
		}
		s.recorderMu.Lock()
		s.workerRecording = true
		p := s.workerRecordPath
		s.recorderMu.Unlock()
		return p, nil
	}
	s.recorderMu.Lock()
	defer s.recorderMu.Unlock()
	if s.recorder != nil {
		return s.recorder.FilePath(), nil
	}
	title := s.Title
	if title == "" && s.Host != nil {
		title = s.Host.Name
	}
	rec, err := StartAsciinemaRecorder(dir, title, cols, rows)
	if err != nil {
		return "", err
	}
	s.recorder = rec
	return rec.FilePath(), nil
}

// StopRecording stops the active asciinema recording and returns the saved file path.
func (s *Session) StopRecording() (string, error) {
	if s == nil {
		return "", nil
	}
	if s.Worker != nil {
		err := s.Worker.StopRecording()
		s.recorderMu.Lock()
		s.workerRecording = false
		p := s.workerRecordPath
		s.recorderMu.Unlock()
		return p, err
	}
	s.recorderMu.Lock()
	rec := s.recorder
	s.recorder = nil
	s.recorderMu.Unlock()
	if rec == nil {
		return "", nil
	}
	path := rec.FilePath()
	err := rec.Close()
	return path, err
}

// IsRecording reports whether asciinema session recording is currently active.
func (s *Session) IsRecording() bool {
	if s == nil {
		return false
	}
	s.recorderMu.Lock()
	defer s.recorderMu.Unlock()
	return s.recorder != nil || s.workerRecording
}

func (s *Session) writeRecording(p []byte) {
	s.recorderMu.Lock()
	rec := s.recorder
	s.recorderMu.Unlock()
	if rec != nil {
		rec.WriteOutput(p)
	}
}

func (s *Session) appendScrollback(data []byte) {
	s.scrollbackMu.Lock()
	defer s.scrollbackMu.Unlock()

	s.scrollback = append(s.scrollback, data...)
	const maxScrollback = 1024 * 1024 // 1 MB
	if len(s.scrollback) > maxScrollback {
		s.scrollback = s.scrollback[len(s.scrollback)-maxScrollback:]
	}
}

// GetScrollbackText returns raw text accumulated in session
func (s *Session) GetScrollbackText() string {
	s.scrollbackMu.RLock()
	defer s.scrollbackMu.RUnlock()
	return string(s.scrollback)
}

// SendInput writes raw string to session PTY
func (s *Session) SendInput(input string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.PTY == nil || s.PTY.Slave == nil {
		return fmt.Errorf("session is closed")
	}

	_, err := io.WriteString(s.PTY.Slave, input)
	return err
}

// IsClosed returns true if session has been terminated or closed
func (s *Session) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Close closes session and all underlying resources
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.cancel
	logger := s.Logger
	sftpClient := s.SFTPClient
	s.SFTPClient = nil
	s.OnSFTPReady = nil
	sshSession := s.SSHSession
	telnetSession := s.TelnetSession
	serialSession := s.SerialSession
	localSession := s.LocalSession
	rdpSession := s.RDPSession
	vncSession := s.VNCSession
	workerHandle := s.Worker
	ptyBridge := s.PTY
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if logger != nil {
		_ = logger.Close()
	}
	if workerHandle != nil {
		_ = workerHandle.Close()
	}
	s.recorderMu.Lock()
	rec := s.recorder
	s.recorder = nil
	s.recorderMu.Unlock()
	if rec != nil {
		_ = rec.Close()
	}
	if sftpClient != nil {
		_ = sftpClient.Close()
	}
	if sshSession != nil {
		_ = sshSession.Close()
	}
	if telnetSession != nil {
		_ = telnetSession.Close()
	}
	if serialSession != nil {
		_ = serialSession.Close()
	}
	if localSession != nil {
		_ = localSession.Close()
	}
	if rdpSession != nil {
		_ = rdpSession.Close()
	}
	if vncSession != nil {
		_ = vncSession.Close()
	}
	if ptyBridge != nil {
		_ = ptyBridge.Close()
	}
	return nil
}

// NotifyDirectory updates the tracked working directory.
func (s *Session) NotifyDirectory(path string) {
	if s.Worker != nil {
		go func(w WorkerHandle, p string) {
			_ = w.NotifyDirectory(p)
		}(s.Worker, path)
	}
	if s.Tracker != nil {
		s.Tracker.NotifyPath(path)
	}
}

// SetSerialBaudRate dynamically changes baud rate of an active serial session
func (s *Session) SetSerialBaudRate(newBaud int) error {
	if s.Worker != nil {
		return s.Worker.SetSerialBaudRate(newBaud)
	}
	s.mu.Lock()
	serialSess := s.SerialSession
	s.mu.Unlock()

	if serialSess == nil {
		return fmt.Errorf("session is not a serial connection")
	}
	return serialSess.SetBaudRate(newBaud)
}

// CurrentSerialBaudRate returns active serial baud rate or 0
func (s *Session) CurrentSerialBaudRate() int {
	s.mu.Lock()
	serialSess := s.SerialSession
	s.mu.Unlock()

	if serialSess == nil {
		return 0
	}
	return serialSess.CurrentBaudRate()
}
