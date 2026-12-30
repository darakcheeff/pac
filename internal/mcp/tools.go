package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	engineSFTP "github.com/darakcheeff/pac/internal/engine/sftp"
	engineSSH "github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/storage"
	cryptoSsh "golang.org/x/crypto/ssh"
)

const (
	maxExecOutputBytes = 256 * 1024 // 256 KB stdout/stderr cap
	maxReadFileBytes   = 256 * 1024 // 256 KB file read cap
)

// ToolDefinition describes an MCP tool schema returned by tools/list.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func toolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "server_info",
			Description: "List SSH hosts accessible under this MCP grant and current upload/read-only policy (never exposes passwords or private keys).",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "ssh_exec",
			Description: "Execute a shell command on an allowed SSH host and return stdout, stderr, and exit_code.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_id": map[string]any{
						"type":        "string",
						"description": "Host ID or name from server_info (optional if grant covers a single host).",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "Shell command to run on the remote host.",
					},
					"timeout_sec": map[string]any{
						"type":        "integer",
						"description": "Optional command timeout in seconds (capped at grant limit).",
					},
				},
				"required": []string{"command"},
			},
		},
		{
			Name:        "sftp_list",
			Description: "List files and directories on an allowed SSH host via SFTP.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_id": map[string]any{"type": "string", "description": "Host ID or name (optional for single-host grant)."},
					"path":    map[string]any{"type": "string", "description": "Remote directory path (default: remote home)."},
				},
			},
		},
		{
			Name:        "sftp_read",
			Description: "Read a UTF-8 text file (up to 256 KB) from an allowed SSH host via SFTP.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_id":     map[string]any{"type": "string", "description": "Host ID or name (optional for single-host grant)."},
					"remote_path": map[string]any{"type": "string", "description": "Absolute or home-relative remote file path."},
				},
				"required": []string{"remote_path"},
			},
		},
		{
			Name:        "sftp_upload",
			Description: "Upload a local file to an allowed SSH host via SFTP (enforces grant upload folder policy).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_id":     map[string]any{"type": "string", "description": "Host ID or name (optional for single-host grant)."},
					"local_path":  map[string]any{"type": "string", "description": "Local file path inside the grant's allowed upload folder."},
					"remote_path": map[string]any{"type": "string", "description": "Destination file path on the remote host."},
				},
				"required": []string{"local_path", "remote_path"},
			},
		},
	}
}

func (s *Server) callTool(name string, rawArgs json.RawMessage) (any, bool) {
	// Re-check grant in SQLite on EVERY tool call so revocation takes effect immediately
	grant, err := GetGrant(s.store, s.grantID)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}

	hosts, err := ResolveAllowedHosts(s.store, grant)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}

	switch name {
	case "server_info":
		type safeHost struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Host        string `json:"host"`
			Port        int    `json:"port"`
			Username    string `json:"username"`
			Tags        string `json:"tags,omitempty"`
			Description string `json:"description,omitempty"`
		}
		list := make([]safeHost, 0, len(hosts))
		for _, h := range hosts {
			port := h.Port
			if port == 0 {
				port = 22
			}
			list = append(list, safeHost{
				ID:          h.ID,
				Name:        h.Name,
				Host:        h.Host,
				Port:        port,
				Username:    h.Username,
				Tags:        h.Tags,
				Description: h.Description,
			})
		}
		return map[string]any{
			"grant_id":            grant.ID,
			"target_type":         grant.TargetType,
			"target_name":         grant.TargetName,
			"read_only":           grant.ReadOnly,
			"command_timeout_sec": grant.CommandTimeoutSec,
			"sftp_upload": map[string]any{
				"mode": grant.UploadMode,
				"dir":  grant.UploadDir,
			},
			"hosts": list,
		}, false

	case "ssh_exec":
		if grant.ReadOnly {
			return map[string]any{"error": "ssh_exec is disabled: MCP grant is read-only"}, true
		}
		var args struct {
			HostID     string `json:"host_id"`
			Command    string `json:"command"`
			TimeoutSec int    `json:"timeout_sec"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return map[string]any{"error": fmt.Sprintf("invalid arguments: %v", err)}, true
		}
		if strings.TrimSpace(args.Command) == "" {
			return map[string]any{"error": "command is required"}, true
		}
		target, err := pickHost(hosts, args.HostID)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		timeoutSec := grant.CommandTimeoutSec
		if args.TimeoutSec > 0 && args.TimeoutSec < timeoutSec {
			timeoutSec = args.TimeoutSec
		}
		return s.execSSHCommand(target, args.Command, time.Duration(timeoutSec)*time.Second)

	case "sftp_list":
		var args struct {
			HostID string `json:"host_id"`
			Path   string `json:"path"`
		}
		_ = json.Unmarshal(rawArgs, &args)
		target, err := pickHost(hosts, args.HostID)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return s.execSFTPList(target, args.Path)

	case "sftp_read":
		var args struct {
			HostID     string `json:"host_id"`
			RemotePath string `json:"remote_path"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.RemotePath) == "" {
			return map[string]any{"error": "remote_path is required"}, true
		}
		target, err := pickHost(hosts, args.HostID)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return s.execSFTPRead(target, args.RemotePath)

	case "sftp_upload":
		var args struct {
			HostID     string `json:"host_id"`
			LocalPath  string `json:"local_path"`
			RemotePath string `json:"remote_path"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return map[string]any{"error": fmt.Sprintf("invalid arguments: %v", err)}, true
		}
		resolvedLocal, err := ValidateUploadPath(grant, args.LocalPath)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		if strings.TrimSpace(args.RemotePath) == "" {
			return map[string]any{"error": "remote_path is required"}, true
		}
		target, err := pickHost(hosts, args.HostID)
		if err != nil {
			return map[string]any{"error": err.Error()}, true
		}
		return s.execSFTPUpload(target, resolvedLocal, args.RemotePath)

	default:
		return map[string]any{"error": fmt.Sprintf("unknown tool: %s", name)}, true
	}
}

func pickHost(hosts []storage.Host, hostID string) (*storage.Host, error) {
	if len(hosts) == 0 {
		return nil, fmt.Errorf("no SSH hosts available under this grant")
	}
	if strings.TrimSpace(hostID) == "" {
		if len(hosts) == 1 {
			h := hosts[0]
			return &h, nil
		}
		return nil, fmt.Errorf("host_id is required when grant covers multiple hosts (%d hosts)", len(hosts))
	}
	for i := range hosts {
		if hosts[i].ID == hostID || strings.EqualFold(hosts[i].Name, hostID) || hosts[i].Host == hostID {
			h := hosts[i]
			return &h, nil
		}
	}
	return nil, fmt.Errorf("host %q is not permitted by this MCP grant", hostID)
}

func (s *Server) dialTargetSSH(ctx context.Context, target *storage.Host) (*cryptoSsh.Client, func(), error) {
	var jumpCl *cryptoSsh.Client
	if target.ProxyJumpHost != "" {
		if jh, err := s.store.GetHost(target.ProxyJumpHost); err == nil && jh != nil {
			if jc, _, jErr := engineSSH.DialSSH(ctx, jh, nil); jErr == nil {
				jumpCl = jc
			}
		}
	}
	cl, _, err := engineSSH.DialSSH(ctx, target, jumpCl)
	if err != nil {
		if jumpCl != nil {
			_ = jumpCl.Close()
		}
		return nil, nil, err
	}
	cleanup := func() {
		_ = cl.Close()
		if jumpCl != nil {
			_ = jumpCl.Close()
		}
	}
	return cl, cleanup, nil
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (lb *limitedBuffer) Write(p []byte) (int, error) {
	rem := lb.limit - lb.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			lb.buf.Write(p[:rem])
			lb.truncated = true
		} else {
			lb.buf.Write(p)
		}
	} else {
		lb.truncated = true
	}
	return len(p), nil
}

func (s *Server) execSSHCommand(target *storage.Host, command string, timeout time.Duration) (any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cl, cleanup, err := s.dialTargetSSH(ctx, target)
	if err != nil {
		return map[string]any{"status": "error", "error": err.Error()}, true
	}
	defer cleanup()

	sess, err := cl.NewSession()
	if err != nil {
		return map[string]any{"status": "error", "error": err.Error()}, true
	}
	defer sess.Close()

	stdout := &limitedBuffer{limit: maxExecOutputBytes}
	stderr := &limitedBuffer{limit: maxExecOutputBytes}
	sess.Stdout = stdout
	sess.Stderr = stderr

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(command)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return map[string]any{
			"status":    "unknown",
			"error":     fmt.Sprintf("command timed out after %v", timeout),
			"stdout":    stdout.buf.String(),
			"stderr":    stderr.buf.String(),
			"truncated": stdout.truncated || stderr.truncated,
		}, true
	case runErr := <-done:
		exitCode := 0
		if runErr != nil {
			if ee, ok := runErr.(*cryptoSsh.ExitError); ok {
				exitCode = ee.ExitStatus()
			} else {
				return map[string]any{
					"status": "unknown",
					"error":  runErr.Error(),
					"stdout": stdout.buf.String(),
					"stderr": stderr.buf.String(),
				}, true
			}
		}
		return map[string]any{
			"status":    "ok",
			"host":      target.Name,
			"exit_code": exitCode,
			"stdout":    stdout.buf.String(),
			"stderr":    stderr.buf.String(),
			"truncated": stdout.truncated || stderr.truncated,
		}, false
	}
}

func (s *Server) execSFTPList(target *storage.Host, remotePath string) (any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cl, cleanup, err := s.dialTargetSSH(ctx, target)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	defer cleanup()

	sftpCl, err := engineSFTP.NewClient(cl)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	defer sftpCl.Close()

	if strings.TrimSpace(remotePath) == "" {
		remotePath = sftpCl.CurrentDir()
	}
	items, err := sftpCl.ListDir(remotePath)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	return map[string]any{
		"host":  target.Name,
		"path":  remotePath,
		"count": len(items),
		"items": items,
	}, false
}

func (s *Server) execSFTPRead(target *storage.Host, remotePath string) (any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cl, cleanup, err := s.dialTargetSSH(ctx, target)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	defer cleanup()

	sftpCl, err := engineSFTP.NewClient(cl)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	defer sftpCl.Close()

	tmpFile, err := os.CreateTemp("", "pac-mcp-read-*")
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if err := sftpCl.DownloadFile(ctx, remotePath, tmpPath, nil); err != nil {
		return map[string]any{"error": err.Error()}, true
	}

	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	truncated := false
	if len(data) > maxReadFileBytes {
		data = data[:maxReadFileBytes]
		truncated = true
	}
	return map[string]any{
		"host":      target.Name,
		"path":      remotePath,
		"size":      len(data),
		"truncated": truncated,
		"content":   string(data),
	}, false
}

func (s *Server) execSFTPUpload(target *storage.Host, localPath, remotePath string) (any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cl, cleanup, err := s.dialTargetSSH(ctx, target)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	defer cleanup()

	sftpCl, err := engineSFTP.NewClient(cl)
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	defer sftpCl.Close()

	if err := sftpCl.UploadFile(ctx, localPath, remotePath, nil); err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	fi, _ := os.Stat(localPath)
	var size int64
	if fi != nil {
		size = fi.Size()
	}
	return map[string]any{
		"status":      "ok",
		"host":        target.Name,
		"local_file":  filepath.Base(localPath),
		"remote_path": remotePath,
		"bytes":       size,
	}, false
}
