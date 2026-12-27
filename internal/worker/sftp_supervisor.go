package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/darakcheeff/pac/internal/engine/sftp"
	"github.com/darakcheeff/pac/internal/storage"
)

// SFTPProcess supervises an isolated `pac --worker=sftp` subprocess and exposes
// thread-safe RPC methods matching the sftp.Client API.
type SFTPProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	enc    *Encoder
	cwd    string
	nextID atomic.Uint64

	mu      sync.Mutex
	pending map[uint64]chan SFTPResponse
	closed  bool
	done    chan struct{}
}

// StartSFTPProcess spawns `pac --worker=sftp` and opens either a local or remote SFTP session.
func StartSFTPProcess(host *storage.Host, local bool, initialDir string) (*SFTPProcess, error) {
	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve executable path: %w", err)
	}

	cmd := exec.Command(exePath, "--worker=sftp")
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to open sftp worker stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("failed to open sftp worker stdout: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("failed to start sftp worker: %w", err)
	}

	sp := &SFTPProcess{
		cmd:     cmd,
		stdin:   stdin,
		enc:     NewEncoder(stdin),
		pending: make(map[uint64]chan SFTPResponse),
		done:    make(chan struct{}),
	}

	go sp.readLoop(NewScanner(stdout))

	resp, err := sp.call(context.Background(), SFTPRequest{
		Type:  SFTPCmdOpen,
		Host:  host,
		Local: local,
		Path:  initialDir,
	})
	if err != nil {
		_ = sp.Close()
		return nil, err
	}
	sp.mu.Lock()
	sp.cwd = resp.Cwd
	sp.mu.Unlock()
	return sp, nil
}

func (sp *SFTPProcess) readLoop(scanner bufioScanner) {
	for scanner.Scan() {
		var resp SFTPResponse
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			continue
		}
		sp.mu.Lock()
		ch, ok := sp.pending[resp.ID]
		if ok {
			delete(sp.pending, resp.ID)
		}
		sp.mu.Unlock()
		if ok {
			ch <- resp
		}
	}

	_ = sp.cmd.Wait()

	sp.mu.Lock()
	sp.closed = true
	for id, ch := range sp.pending {
		ch <- SFTPResponse{ID: id, OK: false, Error: "sftp worker exited unexpectedly"}
		delete(sp.pending, id)
	}
	sp.mu.Unlock()
	close(sp.done)
}

func (sp *SFTPProcess) call(ctx context.Context, req SFTPRequest) (SFTPResponse, error) {
	id := sp.nextID.Add(1)
	req.ID = id
	ch := make(chan SFTPResponse, 1)

	sp.mu.Lock()
	if sp.closed {
		sp.mu.Unlock()
		return SFTPResponse{}, fmt.Errorf("sftp worker is closed")
	}
	sp.pending[id] = ch
	sp.mu.Unlock()

	if err := sp.enc.Send(req); err != nil {
		sp.mu.Lock()
		delete(sp.pending, id)
		sp.mu.Unlock()
		return SFTPResponse{}, err
	}

	select {
	case resp := <-ch:
		if !resp.OK {
			return resp, fmt.Errorf("%s", resp.Error)
		}
		return resp, nil
	case <-ctx.Done():
		sp.mu.Lock()
		delete(sp.pending, id)
		sp.mu.Unlock()
		return SFTPResponse{}, ctx.Err()
	}
}

func (sp *SFTPProcess) IsClosed() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.closed
}

func (sp *SFTPProcess) CurrentDir() string {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.cwd
}

func (sp *SFTPProcess) SetCurrentDir(dir string) {
	sp.mu.Lock()
	sp.cwd = dir
	sp.mu.Unlock()
	_, _ = sp.call(context.Background(), SFTPRequest{Type: SFTPCmdCwd, Path: dir})
}

func (sp *SFTPProcess) ListDir(remotePath string) ([]sftp.FileItem, error) {
	resp, err := sp.call(context.Background(), SFTPRequest{Type: SFTPCmdListDir, Path: remotePath})
	if err != nil {
		return nil, err
	}
	if resp.Cwd != "" {
		sp.mu.Lock()
		sp.cwd = resp.Cwd
		sp.mu.Unlock()
	}
	return resp.Items, nil
}

func (sp *SFTPProcess) Mkdir(remotePath string) error {
	_, err := sp.call(context.Background(), SFTPRequest{Type: SFTPCmdMkdir, Path: remotePath})
	return err
}

func (sp *SFTPProcess) Remove(remotePath string) error {
	_, err := sp.call(context.Background(), SFTPRequest{Type: SFTPCmdRemove, Path: remotePath})
	return err
}

func (sp *SFTPProcess) Rename(oldPath, newPath string) error {
	_, err := sp.call(context.Background(), SFTPRequest{Type: SFTPCmdRename, Path: oldPath, NewPath: newPath})
	return err
}

func (sp *SFTPProcess) UploadFile(ctx context.Context, localPath, remotePath string, _ sftp.ProgressCallback) error {
	_, err := sp.call(ctx, SFTPRequest{Type: SFTPCmdUpload, LocalPath: localPath, RemotePath: remotePath})
	return err
}

func (sp *SFTPProcess) DownloadFile(ctx context.Context, remotePath, localPath string, _ sftp.ProgressCallback) error {
	_, err := sp.call(ctx, SFTPRequest{Type: SFTPCmdDownload, RemotePath: remotePath, LocalPath: localPath})
	return err
}

func (sp *SFTPProcess) Close() error {
	sp.mu.Lock()
	if sp.closed {
		sp.mu.Unlock()
		return nil
	}
	sp.closed = true
	stdin := sp.stdin
	proc := sp.cmd.Process
	sp.mu.Unlock()

	_ = sp.enc.Send(SFTPRequest{Type: SFTPCmdClose})
	if stdin != nil {
		_ = stdin.Close()
	}

	select {
	case <-sp.done:
		return nil
	case <-time.After(1500 * time.Millisecond):
	}
	if proc != nil {
		_ = proc.Signal(syscall.SIGTERM)
	}
	select {
	case <-sp.done:
		return nil
	case <-time.After(500 * time.Millisecond):
	}
	if proc != nil {
		_ = proc.Kill()
	}
	return nil
}
