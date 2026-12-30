package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/session"
)

// RunSessionWorker executes a single terminal session inside an isolated worker process.
// It receives NDJSON Commands on in, sends NDJSON Events on out, and streams terminal I/O
// directly to ptySlave (typically inherited fd 3 from the parent process).
func RunSessionWorker(in io.Reader, out io.Writer, ptySlave *os.File) (retErr error) {
	enc := NewEncoder(out)
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("worker panic: %v\n%s", r, string(debug.Stack()))
			_ = enc.Send(Event{Type: EvtExit, Error: msg})
			retErr = fmt.Errorf("%s", msg)
		}
	}()

	if ptySlave == nil {
		err := fmt.Errorf("missing PTY slave fd")
		_ = enc.Send(Event{Type: EvtError, Error: err.Error()})
		return err
	}

	scanner := NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return err
		}
		return fmt.Errorf("worker EOF before start command")
	}

	var startCmd Command
	if err := json.Unmarshal(scanner.Bytes(), &startCmd); err != nil {
		_ = enc.Send(Event{Type: EvtError, Error: fmt.Sprintf("invalid start command: %v", err)})
		return err
	}
	if startCmd.Type != CmdStart || startCmd.Host == nil {
		err := fmt.Errorf("expected start command with host profile, got %q", startCmd.Type)
		_ = enc.Send(Event{Type: EvtError, Error: err.Error()})
		return err
	}

	// Forward OSC 52 clipboard events to parent GUI process
	session.GlobalClipboardHandler = func(target, text string) {
		_ = enc.Send(Event{Type: EvtOSC52, Target: target, Text: text})
	}

	bridge := pty.FromSlave(ptySlave)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Disable in-worker SFTP auto-connect for Stage 1a until SFTP worker is attached.
	hostCfg := *startCmd.Host
	hostCfg.AutoSFTP = false

	// Apply initial highlight config sent by parent
	if startCmd.HighlightEnabled && len(startCmd.HighlightRules) > 0 {
		session.SetGlobalHighlightConfig(true, startCmd.HighlightRules)
	}

	sess, err := session.StartSessionWithBridge(ctx, &hostCfg, startCmd.Title, startCmd.LogsDir, bridge, nil)
	if err != nil {
		_ = enc.Send(Event{Type: EvtError, Error: err.Error()})
		_ = ptySlave.Close()
		return err
	}
	defer sess.Close()

	if startCmd.Rows > 0 && startCmd.Cols > 0 {
		sess.Resize(startCmd.Rows, startCmd.Cols)
	}

	exitSent := make(chan struct{}, 1)
	sendExit := func(errStr string) {
		select {
		case exitSent <- struct{}{}:
			_ = enc.Send(Event{Type: EvtExit, Error: errStr})
		default:
		}
	}

	sess.OnDirectoryChanged = func(path string) {
		_ = enc.Send(Event{Type: EvtDirChanged, Path: path})
	}
	sess.OnHealthChanged = func(stalled bool, reason string) {
		if stalled {
			_ = enc.Send(Event{Type: EvtStall, Reason: reason})
		} else {
			_ = enc.Send(Event{Type: EvtRecovered})
		}
	}
	sess.OnCommandFinished = func(exitCode int) {
		_ = enc.Send(Event{Type: EvtCmdDone, ExitCode: exitCode})
	}
	sess.OnExit = func(exitErr error) {
		errStr := ""
		if exitErr != nil {
			errStr = exitErr.Error()
		}
		sendExit(errStr)
		cancel()
	}

	if err := enc.Send(Event{Type: EvtReady, ID: sess.ID}); err != nil {
		return err
	}

	// Command loop reads from parent until close/EOF
	cmdDone := make(chan struct{})
	go func() {
		defer close(cmdDone)
		for scanner.Scan() {
			var cmd Command
			if uErr := json.Unmarshal(scanner.Bytes(), &cmd); uErr != nil {
				continue
			}
			switch cmd.Type {
			case CmdResize:
				if cmd.Rows > 0 && cmd.Cols > 0 {
					sess.Resize(cmd.Rows, cmd.Cols)
				}
			case CmdSetBaud:
				if err := sess.SetSerialBaudRate(cmd.BaudRate); err != nil {
					_ = enc.Send(Event{Type: EvtError, Error: err.Error()})
				}
			case CmdRecordStart:
				p, err := sess.StartRecording(cmd.Dir, cmd.Cols, cmd.Rows)
				if err != nil {
					_ = enc.Send(Event{Type: EvtError, Error: err.Error()})
				} else {
					_ = enc.Send(Event{Type: EvtRecordStarted, Path: p})
				}
			case CmdRecordStop:
				p, err := sess.StopRecording()
				if err != nil {
					_ = enc.Send(Event{Type: EvtError, Error: err.Error()})
				} else {
					_ = enc.Send(Event{Type: EvtRecordStopped, Path: p})
				}
			case CmdNotifyDir:
				sess.NotifyDirectory(cmd.Path)
			case CmdHighlight:
				sess.SetHighlightConfig(cmd.HighlightEnabled, cmd.HighlightRules)
			case CmdPing:
				_ = enc.Send(Event{Type: EvtPong})
			case CmdClose:
				cancel()
				_ = sess.Close()
				sendExit("")
				return
			}
		}
		// Parent closed stdin pipe (or crashed) — clean up worker to prevent orphans.
		cancel()
		_ = sess.Close()
	}()

	select {
	case <-ctx.Done():
	case <-cmdDone:
	}

	sendExit("")
	return nil
}
