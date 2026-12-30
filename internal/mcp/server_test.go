package mcp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/darakcheeff/pac/internal/storage"
)

func TestMCPServer_InitializeListInfoAndRevoke(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mcp.db")
	store, err := storage.NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	h := &storage.Host{
		ID:       "h-1",
		GroupID:  "root",
		Name:     "ProdAPI",
		Protocol: storage.ProtoSSH,
		Host:     "10.0.0.5",
		Port:     22,
		Username: "deploy",
		Password: "SUPER_SECRET_PASSWORD",
	}
	if err := store.SaveHost(h); err != nil {
		t.Fatalf("SaveHost: %v", err)
	}

	grant := Grant{
		ID:         NewGrantID(),
		TargetType: "host",
		TargetID:   h.ID,
		TargetName: h.Name,
		UploadMode: UploadModeDeny,
	}
	if err := UpsertGrant(store, grant); err != nil {
		t.Fatalf("UpsertGrant: %v", err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"server_info","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := RunStdioServer(store, grant.ID, strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunStdioServer: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}

	// Ensure password is NEVER leaked in server_info
	if strings.Contains(lines[2], "SUPER_SECRET_PASSWORD") {
		t.Fatalf("password leaked in server_info response!")
	}
	if !strings.Contains(lines[2], "ProdAPI") {
		t.Fatalf("expected ProdAPI in server_info, got: %s", lines[2])
	}

	// Revoke grant and verify immediate rejection
	if err := RevokeGrant(store, grant.ID); err != nil {
		t.Fatalf("RevokeGrant: %v", err)
	}
	var out2 bytes.Buffer
	_ = RunStdioServer(store, grant.ID, strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"server_info","arguments":{}}}`+"\n"), &out2)

	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	_ = json.Unmarshal(out2.Bytes(), &resp)
	if !resp.Result.IsError {
		t.Fatalf("expected revoked grant to return isError=true, got: %s", out2.String())
	}
}

func TestValidateUploadPath_BlocksTraversalAndSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	allowedDir := filepath.Join(base, "dist")
	secretDir := filepath.Join(base, "secrets")
	_ = os.MkdirAll(allowedDir, 0700)
	_ = os.MkdirAll(secretDir, 0700)

	goodFile := filepath.Join(allowedDir, "app.bin")
	secretFile := filepath.Join(secretDir, "id_rsa")
	_ = os.WriteFile(goodFile, []byte("ok"), 0600)
	_ = os.WriteFile(secretFile, []byte("secret"), 0600)

	symlinkEscape := filepath.Join(allowedDir, "evil_link")
	_ = os.Symlink(secretFile, symlinkEscape)

	// Deny mode blocks everything
	denyGrant := &Grant{UploadMode: UploadModeDeny, UploadDir: allowedDir}
	if _, err := ValidateUploadPath(denyGrant, goodFile); err == nil {
		t.Fatalf("expected deny mode to reject upload")
	}

	// Folder mode allows goodFile, blocks ../ traversal and symlink escape
	folderGrant := &Grant{UploadMode: UploadModeFolder, UploadDir: allowedDir}
	if _, err := ValidateUploadPath(folderGrant, goodFile); err != nil {
		t.Fatalf("expected goodFile to be allowed: %v", err)
	}
	if _, err := ValidateUploadPath(folderGrant, filepath.Join(allowedDir, "..", "secrets", "id_rsa")); err == nil {
		t.Fatalf("expected ../ traversal to be blocked")
	}
	if _, err := ValidateUploadPath(folderGrant, symlinkEscape); err == nil {
		t.Fatalf("expected symlink escape to be blocked")
	}
}
