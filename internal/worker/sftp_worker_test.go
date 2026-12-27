package worker

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunSFTPWorkerLocalCRUD(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	done := make(chan error, 1)
	go func() {
		defer outW.Close()
		done <- RunSFTPWorker(inR, outW)
	}()

	enc := NewEncoder(inW)
	scanner := NewScanner(outR)
	call := func(req SFTPRequest) SFTPResponse {
		t.Helper()
		if err := enc.Send(req); err != nil {
			t.Fatalf("send %s failed: %v", req.Type, err)
		}
		if !scanner.Scan() {
			t.Fatalf("EOF waiting for %s response (err=%v)", req.Type, scanner.Err())
		}
		var resp SFTPResponse
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal %s response failed: %v", req.Type, err)
		}
		if !resp.OK {
			t.Fatalf("%s returned error: %s", req.Type, resp.Error)
		}
		return resp
	}

	tmpDir := t.TempDir()
	openResp := call(SFTPRequest{ID: 1, Type: SFTPCmdOpen, Local: true, Path: tmpDir})
	if openResp.Cwd != tmpDir {
		t.Fatalf("expected cwd %s, got %s", tmpDir, openResp.Cwd)
	}

	sub := filepath.Join(tmpDir, "sub")
	call(SFTPRequest{ID: 2, Type: SFTPCmdMkdir, Path: sub})

	listResp := call(SFTPRequest{ID: 3, Type: SFTPCmdListDir, Path: tmpDir})
	if len(listResp.Items) != 1 || listResp.Items[0].Name != "sub" {
		t.Fatalf("unexpected list response: %+v", listResp.Items)
	}

	src := filepath.Join(tmpDir, "src.txt")
	dst := filepath.Join(sub, "dst.txt")
	if err := os.WriteFile(src, []byte("sftp-worker-ok"), 0600); err != nil {
		t.Fatal(err)
	}
	call(SFTPRequest{ID: 4, Type: SFTPCmdUpload, LocalPath: src, RemotePath: dst})
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "sftp-worker-ok" {
		t.Fatalf("uploaded content mismatch: %q err=%v", got, err)
	}

	call(SFTPRequest{ID: 5, Type: SFTPCmdRemove, Path: sub})
	call(SFTPRequest{ID: 6, Type: SFTPCmdClose})
	_ = inW.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sftp worker returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sftp worker did not exit cleanly")
	}
}
