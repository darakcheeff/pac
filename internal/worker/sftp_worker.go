package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime/debug"
	"time"

	"github.com/darakcheeff/pac/internal/engine/sftp"
	"github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/storage"
	cryptoSsh "golang.org/x/crypto/ssh"
)

// SFTP worker command types.
const (
	SFTPCmdOpen     = "open"
	SFTPCmdListDir  = "list_dir"
	SFTPCmdMkdir    = "mkdir"
	SFTPCmdRemove   = "remove"
	SFTPCmdRename   = "rename"
	SFTPCmdUpload   = "upload"
	SFTPCmdDownload = "download"
	SFTPCmdCwd      = "cwd"
	SFTPCmdPing     = "ping"
	SFTPCmdClose    = "close"
)

// SFTPRequest is an NDJSON request sent to `pac --worker=sftp`.
type SFTPRequest struct {
	ID         uint64        `json:"id"`
	Type       string        `json:"type"`
	Host       *storage.Host `json:"host,omitempty"`
	Local      bool          `json:"local,omitempty"`
	Path       string        `json:"path,omitempty"`
	NewPath    string        `json:"new_path,omitempty"`
	LocalPath  string        `json:"local_path,omitempty"`
	RemotePath string        `json:"remote_path,omitempty"`
}

// SFTPResponse is an NDJSON response emitted by `pac --worker=sftp`.
type SFTPResponse struct {
	ID    uint64          `json:"id"`
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Cwd   string          `json:"cwd,omitempty"`
	Items []sftp.FileItem `json:"items,omitempty"`
}

// RunSFTPWorker executes isolated SFTP/local-filesystem operations over NDJSON stdio.
func RunSFTPWorker(in io.Reader, out io.Writer) (retErr error) {
	enc := NewEncoder(out)
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("sftp worker panic: %v\n%s", r, string(debug.Stack()))
			_ = enc.Send(SFTPResponse{OK: false, Error: msg})
			retErr = fmt.Errorf("%s", msg)
		}
	}()

	var client *sftp.Client
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()

	scanner := NewScanner(in)
	for scanner.Scan() {
		var req SFTPRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = enc.Send(SFTPResponse{OK: false, Error: fmt.Sprintf("invalid request: %v", err)})
			continue
		}

		switch req.Type {
		case SFTPCmdPing:
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})

		case SFTPCmdOpen:
			if client != nil {
				_ = client.Close()
				client = nil
			}
			if req.Local {
				client = sftp.NewLocalClient(req.Path)
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: true, Cwd: client.CurrentDir()})
				continue
			}
			if req.Host == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "host is required"})
				continue
			}
			host := req.Host
			dialFn := func() (*cryptoSsh.Client, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				cl, _, err := ssh.DialSSH(ctx, host, nil)
				return cl, err
			}
			sshCl, err := dialFn()
			if err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			sftpCl, err := sftp.NewClient(sshCl)
			if err != nil {
				_ = sshCl.Close()
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			sftpCl.SetReconnectDialer(dialFn)
			ka := host.SSHKeepAliveInterval
			if ka == 0 {
				ka = 15
			}
			if ka > 0 {
				sftpCl.StartKeepAlive(time.Duration(ka) * time.Second)
			}
			client = sftpCl
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true, Cwd: client.CurrentDir()})

		case SFTPCmdCwd:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			if req.Path != "" {
				client.SetCurrentDir(req.Path)
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true, Cwd: client.CurrentDir()})

		case SFTPCmdListDir:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			items, err := client.ListDir(req.Path)
			if err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true, Items: items, Cwd: client.CurrentDir()})

		case SFTPCmdMkdir:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			if err := client.Mkdir(req.Path); err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})

		case SFTPCmdRemove:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			if err := client.Remove(req.Path); err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})

		case SFTPCmdRename:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			if err := client.Rename(req.Path, req.NewPath); err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})

		case SFTPCmdUpload:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			if err := client.UploadFile(context.Background(), req.LocalPath, req.RemotePath, nil); err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})

		case SFTPCmdDownload:
			if client == nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: "sftp client not open"})
				continue
			}
			if err := client.DownloadFile(context.Background(), req.RemotePath, req.LocalPath, nil); err != nil {
				_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: err.Error()})
				continue
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})

		case SFTPCmdClose:
			if client != nil {
				_ = client.Close()
				client = nil
			}
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: true})
			return nil

		default:
			_ = enc.Send(SFTPResponse{ID: req.ID, OK: false, Error: fmt.Sprintf("unknown command: %s", req.Type)})
		}
	}

	return scanner.Err()
}
