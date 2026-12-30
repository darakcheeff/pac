package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
)

// SessionProcess supervises an isolated `pac --worker=session` child process.
type SessionProcess struct {
	ID      string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	enc     *Encoder
	mu      sync.Mutex
	closed  bool
	exitErr error
	done    chan struct{}

	OnExit             func(err error)
	OnDirectoryChanged func(path string)
	OnOSC52            func(target, text string)
	OnRecordChanged    func(recording bool, path string)
	OnHealthChanged    func(stalled bool, reason string)
	OnCommandFinished  func(exitCode int)
}

// StartSessionProcess spawns a detached session worker process sharing ptySlave as fd 3.
func StartSessionProcess(ctx context.Context, host *storage.Host, title, logsDir string, ptySlave *os.File, rows, cols int) (*SessionProcess, error) {
	if host == nil {
		return nil, fmt.Errorf("host is nil")
	}
	if ptySlave == nil {
		return nil, fmt.Errorf("ptySlave is nil")
	}

	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve executable path: %w", err)
	}

	cmd := exec.CommandContext(ctx, exePath, "--worker=session")
	cmd.ExtraFiles = []*os.File{ptySlave} // inherited as fd 3 inside worker
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to open worker stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("failed to open worker stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("failed to start session worker: %w", err)
	}

	sp := &SessionProcess{
		cmd:   cmd,
		stdin: stdin,
		enc:   NewEncoder(stdin),
		done:  make(chan struct{}),
	}

	hlEnabled, hlRules := session.GetGlobalHighlightConfig()
	// Send initial start command
	if err := sp.enc.Send(Command{
		Type:             CmdStart,
		Host:             host,
		Title:            title,
		LogsDir:          logsDir,
		Rows:             rows,
		Cols:             cols,
		HighlightEnabled: hlEnabled,
		HighlightRules:   hlRules,
	}); err != nil {
		_ = sp.Close()
		return nil, fmt.Errorf("failed to send start command to worker: %w", err)
	}

	// Wait for EvtReady or EvtError before returning
	scanner := NewScanner(stdout)
	if !scanner.Scan() {
		waitErr := cmd.Wait()
		_ = stdin.Close()
		if waitErr != nil {
			return nil, fmt.Errorf("session worker exited before ready: %w", waitErr)
		}
		return nil, fmt.Errorf("session worker closed stdout before ready")
	}

	var firstEvt Event
	if err := json.Unmarshal(scanner.Bytes(), &firstEvt); err != nil {
		_ = sp.Close()
		return nil, fmt.Errorf("invalid ready event from worker: %w", err)
	}
	if firstEvt.Type == EvtError {
		_ = sp.Close()
		return nil, fmt.Errorf("%s", firstEvt.Error)
	}
	if firstEvt.Type != EvtReady {
		_ = sp.Close()
		return nil, fmt.Errorf("unexpected first event from worker: %q", firstEvt.Type)
	}
	sp.ID = firstEvt.ID

	// Monitor worker events & unexpected crash/exit
	go sp.readEvents(scanner)
	return sp, nil
}

func (sp *SessionProcess) readEvents(scanner bufioScanner) {
	var reportedExit bool
	var exitErr error

	for scanner.Scan() {
		var evt Event
		if err := json.Unmarshal(scanner.Bytes(), &evt); err != nil {
			continue
		}
		switch evt.Type {
		case EvtDirChanged:
			sp.mu.Lock()
			cb := sp.OnDirectoryChanged
			sp.mu.Unlock()
			if cb != nil {
				cb(evt.Path)
			}
		case EvtOSC52:
			sp.mu.Lock()
			cb := sp.OnOSC52
			sp.mu.Unlock()
			if cb != nil {
				cb(evt.Target, evt.Text)
			}
		case EvtRecordStarted:
			sp.mu.Lock()
			cb := sp.OnRecordChanged
			sp.mu.Unlock()
			if cb != nil {
				cb(true, evt.Path)
			}
		case EvtRecordStopped:
			sp.mu.Lock()
			cb := sp.OnRecordChanged
			sp.mu.Unlock()
			if cb != nil {
				cb(false, evt.Path)
			}
		case EvtStall:
			sp.mu.Lock()
			cb := sp.OnHealthChanged
			sp.mu.Unlock()
			if cb != nil {
				cb(true, evt.Reason)
			}
		case EvtRecovered:
			sp.mu.Lock()
			cb := sp.OnHealthChanged
			sp.mu.Unlock()
			if cb != nil {
				cb(false, "")
			}
		case EvtCmdDone:
			sp.mu.Lock()
			cb := sp.OnCommandFinished
			sp.mu.Unlock()
			if cb != nil {
				cb(evt.ExitCode)
			}
		case EvtExit:
			reportedExit = true
			if evt.Error != "" {
				exitErr = fmt.Errorf("%s", evt.Error)
			}
		}
	}

	waitErr := sp.cmd.Wait()
	if !reportedExit && waitErr != nil {
		exitErr = fmt.Errorf("session worker crashed: %w", waitErr)
	}

	sp.mu.Lock()
	sp.closed = true
	sp.exitErr = exitErr
	cb := sp.OnExit
	sp.mu.Unlock()

	close(sp.done)
	if cb != nil {
		cb(exitErr)
	}
}

type bufioScanner interface {
	Scan() bool
	Bytes() []byte
}

func (sp *SessionProcess) send(cmd Command) error {
	sp.mu.Lock()
	closed := sp.closed
	sp.mu.Unlock()
	if closed {
		return fmt.Errorf("session worker is closed")
	}
	return sp.enc.Send(cmd)
}

func (sp *SessionProcess) Resize(rows, cols int) error {
	return sp.send(Command{Type: CmdResize, Rows: rows, Cols: cols})
}

func (sp *SessionProcess) SetSerialBaudRate(baud int) error {
	return sp.send(Command{Type: CmdSetBaud, BaudRate: baud})
}

func (sp *SessionProcess) StartRecording(dir string, cols, rows int) error {
	return sp.send(Command{Type: CmdRecordStart, Dir: dir, Cols: cols, Rows: rows})
}

func (sp *SessionProcess) StopRecording() error {
	return sp.send(Command{Type: CmdRecordStop})
}

func (sp *SessionProcess) NotifyDirectory(path string) error {
	return sp.send(Command{Type: CmdNotifyDir, Path: path})
}

func (sp *SessionProcess) SetHighlightConfig(enabled bool, rules []session.HighlightRule) error {
	return sp.send(Command{Type: CmdHighlight, HighlightEnabled: enabled, HighlightRules: rules})
}

func (sp *SessionProcess) IsAlive() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return !sp.closed
}

// Close terminates the worker process promptly without waiting indefinitely on a hung process.
func (sp *SessionProcess) Close() error {
	sp.mu.Lock()
	if sp.closed {
		sp.mu.Unlock()
		return nil
	}
	sp.closed = true
	stdin := sp.stdin
	proc := sp.cmd.Process
	sp.mu.Unlock()

	// Send graceful close asynchronously so a full stdin pipe on a hung worker cannot block Close().
	go func() {
		_ = sp.enc.Send(Command{Type: CmdClose})
		if stdin != nil {
			_ = stdin.Close()
		}
	}()

	select {
	case <-sp.done:
		return nil
	case <-time.After(300 * time.Millisecond):
	}

	if proc != nil {
		_ = proc.Signal(syscall.SIGTERM)
	}
	select {
	case <-sp.done:
		return nil
	case <-time.After(200 * time.Millisecond):
	}

	if proc != nil {
		_ = proc.Kill()
	}
	return nil
}
