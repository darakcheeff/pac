package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/darakcheeff/pac/internal/storage"
)

const grantsSettingKey = "mcp_grants_json"

const (
	UploadModeDeny   = "deny"
	UploadModeFolder = "folder"
)

// Grant defines scoped MCP access granted to an AI agent for a single host or group.
type Grant struct {
	ID                string    `json:"id"`
	TargetType        string    `json:"target_type"` // "host" or "group"
	TargetID          string    `json:"target_id"`
	TargetName        string    `json:"target_name"`
	UploadMode        string    `json:"upload_mode"` // "deny" (default) or "folder"
	UploadDir         string    `json:"upload_dir,omitempty"`
	ReadOnly          bool      `json:"read_only"` // if true, blocks ssh_exec and sftp_upload
	CommandTimeoutSec int       `json:"command_timeout_sec"`
	CreatedAt         time.Time `json:"created_at"`
}

// NewGrantID generates a cryptographically random 128-bit grant token.
func NewGrantID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "mcp-" + hex.EncodeToString(b[:])
}

// LoadGrants loads all active MCP grants from SQLite settings.
func LoadGrants(store *storage.Store) ([]Grant, error) {
	if store == nil {
		return nil, fmt.Errorf("store is nil")
	}
	raw, err := store.GetSetting(grantsSettingKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var grants []Grant
	if err := json.Unmarshal([]byte(raw), &grants); err != nil {
		return nil, fmt.Errorf("invalid mcp grants json: %w", err)
	}
	return grants, nil
}

// SaveGrants persists all MCP grants to SQLite settings.
func SaveGrants(store *storage.Store, grants []Grant) error {
	if store == nil {
		return fmt.Errorf("store is nil")
	}
	data, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	return store.SaveSetting(grantsSettingKey, string(data))
}

// GetGrant finds an active grant by ID (re-read from SQLite so revocations take effect immediately).
func GetGrant(store *storage.Store, grantID string) (*Grant, error) {
	if strings.TrimSpace(grantID) == "" {
		return nil, fmt.Errorf("grant id is required")
	}
	grants, err := LoadGrants(store)
	if err != nil {
		return nil, err
	}
	for i := range grants {
		if grants[i].ID == grantID {
			g := grants[i]
			if g.UploadMode == "" {
				g.UploadMode = UploadModeDeny
			}
			if g.CommandTimeoutSec <= 0 {
				g.CommandTimeoutSec = 30
			}
			return &g, nil
		}
	}
	return nil, fmt.Errorf("MCP grant not found or revoked")
}

// FindGrantForTarget returns an existing grant for a host or group, if any.
func FindGrantForTarget(store *storage.Store, targetType, targetID string) (*Grant, error) {
	grants, err := LoadGrants(store)
	if err != nil {
		return nil, err
	}
	for i := range grants {
		if grants[i].TargetType == targetType && grants[i].TargetID == targetID {
			g := grants[i]
			return &g, nil
		}
	}
	return nil, nil
}

// UpsertGrant saves or updates a grant in SQLite.
func UpsertGrant(store *storage.Store, g Grant) error {
	if g.ID == "" {
		g.ID = NewGrantID()
	}
	if g.UploadMode == "" {
		g.UploadMode = UploadModeDeny
	}
	if g.CommandTimeoutSec <= 0 {
		g.CommandTimeoutSec = 30
	}
	if g.CreatedAt.IsZero() {
		g.CreatedAt = time.Now()
	}

	grants, _ := LoadGrants(store)
	replaced := false
	for i := range grants {
		if grants[i].ID == g.ID || (grants[i].TargetType == g.TargetType && grants[i].TargetID == g.TargetID) {
			grants[i] = g
			replaced = true
			break
		}
	}
	if !replaced {
		grants = append(grants, g)
	}
	return SaveGrants(store, grants)
}

// RevokeGrant removes a grant by ID so all future agent calls are immediately rejected.
func RevokeGrant(store *storage.Store, grantID string) error {
	grants, err := LoadGrants(store)
	if err != nil {
		return err
	}
	out := make([]Grant, 0, len(grants))
	for _, g := range grants {
		if g.ID != grantID {
			out = append(out, g)
		}
	}
	return SaveGrants(store, out)
}

// ResolveAllowedHosts returns only the SSH hosts permitted by the given grant.
func ResolveAllowedHosts(store *storage.Store, grant *Grant) ([]storage.Host, error) {
	if store == nil || grant == nil {
		return nil, fmt.Errorf("invalid store or grant")
	}
	if grant.TargetType == "host" {
		h, err := store.GetHost(grant.TargetID)
		if err != nil || h == nil {
			return nil, fmt.Errorf("granted host %q not found", grant.TargetID)
		}
		if h.Protocol != storage.ProtoSSH {
			return nil, fmt.Errorf("granted host %q is not an SSH host (protocol=%s)", h.Name, h.Protocol)
		}
		return []storage.Host{*h}, nil
	}

	// Group grant: include target group and all nested descendant groups
	allGroups, err := store.GetAllGroups()
	if err != nil {
		return nil, err
	}
	allowedGroups := map[string]bool{grant.TargetID: true}
	changed := true
	for changed {
		changed = false
		for _, g := range allGroups {
			if !allowedGroups[g.ID] && allowedGroups[g.ParentID] {
				allowedGroups[g.ID] = true
				changed = true
			}
		}
	}

	allHosts, err := store.GetAllHosts()
	if err != nil {
		return nil, err
	}
	var allowed []storage.Host
	for _, h := range allHosts {
		if h.Protocol != storage.ProtoSSH {
			continue
		}
		gid := h.GroupID
		if gid == "" {
			gid = "root"
		}
		if allowedGroups[gid] {
			allowed = append(allowed, h)
		}
	}
	return allowed, nil
}

// ValidateUploadPath ensures localPath is permitted by grant's upload policy and
// prevents path traversal or symlink escapes outside UploadDir.
func ValidateUploadPath(grant *Grant, localPath string) (string, error) {
	if grant == nil {
		return "", fmt.Errorf("grant is nil")
	}
	if grant.ReadOnly {
		return "", fmt.Errorf("upload blocked: grant is read-only")
	}
	if grant.UploadMode != UploadModeFolder {
		return "", fmt.Errorf("sftp_upload is disabled for this MCP grant (mode=%s)", grant.UploadMode)
	}
	if strings.TrimSpace(grant.UploadDir) == "" {
		return "", fmt.Errorf("sftp_upload folder is not configured")
	}
	if strings.TrimSpace(localPath) == "" {
		return "", fmt.Errorf("local_path is required")
	}

	allowedRoot, err := filepath.EvalSymlinks(filepath.Clean(grant.UploadDir))
	if err != nil {
		return "", fmt.Errorf("invalid configured upload_dir: %w", err)
	}
	resolvedFile, err := filepath.EvalSymlinks(filepath.Clean(localPath))
	if err != nil {
		return "", fmt.Errorf("local_path cannot be resolved: %w", err)
	}
	fi, err := os.Stat(resolvedFile)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return "", fmt.Errorf("local_path must be a file, not a directory")
	}

	rel, err := filepath.Rel(allowedRoot, resolvedFile)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("access denied: %q is outside allowed upload folder %q", localPath, allowedRoot)
	}
	return resolvedFile, nil
}

// BuildClientConfigSnippet returns a ready-to-paste MCP server JSON block for Antigravity / Claude Code / Codex.
func BuildClientConfigSnippet(exePath string, grant Grant) string {
	if exePath == "" {
		exePath = "pac"
	}
	safeName := strings.ToLower(strings.ReplaceAll(grant.TargetName, " ", "-"))
	if safeName == "" {
		safeName = "host"
	}
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"pac-" + safeName: map[string]any{
				"command": exePath,
				"args":    []string{"--mcp", "--grant=" + grant.ID},
			},
		},
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return string(b)
}
