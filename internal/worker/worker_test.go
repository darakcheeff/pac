package worker

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/storage"
)

func TestRunSessionWorkerLocalAndControls(t *testing.T) {
	bridge, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open failed: %v", err)
	}
	defer bridge.Master.Close()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	done := make(chan error, 1)
	go func() {
		defer outW.Close()
		done <- RunSessionWorker(inR, outW, bridge.Slave)
	}()

	enc := NewEncoder(inW)
	if err := enc.Send(Command{
		Type: CmdStart,
		Host: &storage.Host{
			ID:       "worker-local-1",
			Name:     "Worker Local",
			Protocol: storage.ProtoLocal,
			Host:     "/bin/sh",
		},
		Title: "Worker Local",
		Rows:  24,
		Cols:  80,
	}); err != nil {
		t.Fatalf("send start failed: %v", err)
	}

	scanner := NewScanner(outR)
	if !scanner.Scan() {
		t.Fatalf("expected EvtReady, got EOF (err=%v)", scanner.Err())
	}
	var ready Event
	if err := json.Unmarshal(scanner.Bytes(), &ready); err != nil {
		t.Fatalf("unmarshal ready failed: %v", err)
	}
	if ready.Type != EvtReady || ready.ID == "" {
		t.Fatalf("unexpected ready event: %+v", ready)
	}

	// Verify ping/pong
	if err := enc.Send(Command{Type: CmdPing}); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatal("expected EvtPong")
	}
	var pong Event
	_ = json.Unmarshal(scanner.Bytes(), &pong)
	if pong.Type != EvtPong {
		t.Fatalf("expected pong, got %+v", pong)
	}

	// Verify resize & asciinema recording commands
	castDir := filepath.Join(t.TempDir(), "casts")
	if err := enc.Send(Command{Type: CmdRecordStart, Dir: castDir, Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatal("expected EvtRecordStarted")
	}
	var recStart Event
	_ = json.Unmarshal(scanner.Bytes(), &recStart)
	if recStart.Type != EvtRecordStarted || recStart.Path == "" {
		t.Fatalf("unexpected record_started event: %+v", recStart)
	}

	// Send command through PTY master and check direct kernel-speed output
	if _, err := bridge.Master.Write([]byte("echo WORKER_PTY_OK\n")); err != nil {
		t.Fatal(err)
	}
	outBuf := make([]byte, 4096)
	deadline := time.Now().Add(3 * time.Second)
	var collected string
	for time.Now().Before(deadline) && !strings.Contains(collected, "WORKER_PTY_OK") {
		n, _ := bridge.Master.Read(outBuf)
		if n > 0 {
			collected += string(outBuf[:n])
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !strings.Contains(collected, "WORKER_PTY_OK") {
		t.Fatalf("expected WORKER_PTY_OK on PTY master, got %q", collected)
	}

	if err := enc.Send(Command{Type: CmdResize, Rows: 30, Cols: 100}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Send(Command{Type: CmdRecordStop}); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() {
		t.Fatal("expected EvtRecordStopped")
	}
	var recStop Event
	_ = json.Unmarshal(scanner.Bytes(), &recStop)
	if recStop.Type != EvtRecordStopped || recStop.Path != recStart.Path {
		t.Fatalf("unexpected record_stopped event: %+v", recStop)
	}
	if _, err := os.Stat(recStop.Path); err != nil {
		t.Fatalf("expected cast file at %s: %v", recStop.Path, err)
	}

	// Graceful close (drain stdout pipe like Supervisor.readEvents does)
	_ = enc.Send(Command{Type: CmdClose})
	_ = inW.Close()
	for scanner.Scan() {
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not exit cleanly after CmdClose")
	}
}
