package keepassxc

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/darakcheeff/pac/internal/storage"
	"golang.org/x/crypto/nacl/box"
)

const associationSettingKey = "keepassxc_association_json"

var (
	runtimeAssocMu sync.RWMutex
	runtimeAssoc   *Association
)

// SetRuntimeAssociation caches the active KeePassXC pairing in memory (and env for worker children).
func SetRuntimeAssociation(a *Association) {
	runtimeAssocMu.Lock()
	if a != nil {
		cp := *a
		runtimeAssoc = &cp
		if data, err := json.Marshal(a); err == nil {
			_ = os.Setenv("PAC_KPXC_ASSOC", string(data))
		}
	} else {
		runtimeAssoc = nil
		_ = os.Unsetenv("PAC_KPXC_ASSOC")
	}
	runtimeAssocMu.Unlock()
}

// GetRuntimeAssociation returns the cached KeePassXC pairing (falling back to PAC_KPXC_ASSOC env for workers).
func GetRuntimeAssociation() *Association {
	runtimeAssocMu.RLock()
	a := runtimeAssoc
	runtimeAssocMu.RUnlock()
	if a != nil {
		cp := *a
		return &cp
	}
	if raw := strings.TrimSpace(os.Getenv("PAC_KPXC_ASSOC")); raw != "" {
		var parsed Association
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed.ID != "" && parsed.IDKey != "" {
			return &parsed
		}
	}
	return nil
}

// Association stores the non-sensitive pairing token created with KeePassXC Browser Integration.
// No master password or .kdbx path is ever stored in PAC.
type Association struct {
	ID    string `json:"id"`
	IDKey string `json:"id_key"` // base64(32-byte public identification key)
}

// LoginEntry represents a credential returned by KeePassXC get-logins.
type LoginEntry struct {
	Login    string `json:"login"`
	Password string `json:"password"`
	Name     string `json:"name"`
	UUID     string `json:"uuid"`
}

// Client speaks the official KeePassXC Browser Protocol (NaCl Curve25519 + XSalsa20-Poly1305)
// over KeePassXC's local Unix domain socket.
type Client struct {
	conn       net.Conn
	dec        *json.Decoder
	clientID   string
	clientPub  [32]byte
	clientPriv [32]byte
	serverPub  [32]byte
	version    string
}

// FindSocketPath locates KeePassXC's running BrowserServer Unix socket across native, Flatpak, and Snap installs.
func FindSocketPath() string {
	if custom := strings.TrimSpace(os.Getenv("KEEPASSXC_BROWSER_SOCKET")); custom != "" {
		if _, err := os.Stat(custom); err == nil {
			return custom
		}
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	candidates := []string{
		filepath.Join(runtimeDir, "org.keepassxc.KeePassXC.BrowserServer"),
		filepath.Join(runtimeDir, "app", "org.keepassxc.KeePassXC", "org.keepassxc.KeePassXC.BrowserServer"),
		filepath.Join(runtimeDir, "snap.keepassxc", "org.keepassxc.KeePassXC.BrowserServer"),
		filepath.Join(runtimeDir, "kpxc_server"),
		"/tmp/kpxc_server",
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && (fi.Mode()&os.ModeSocket != 0) {
			return p
		}
	}
	return ""
}

// Connect dials the KeePassXC BrowserServer Unix socket and completes the change-public-keys handshake.
func Connect(socketPath string) (*Client, error) {
	if socketPath == "" {
		socketPath = FindSocketPath()
	}
	if socketPath == "" {
		return nil, fmt.Errorf("KeePassXC Browser socket not found (is KeePassXC running with Browser Integration enabled?)")
	}

	conn, err := net.DialTimeout("unix", socketPath, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to KeePassXC socket %s: %w", socketPath, err)
	}

	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var cidBytes [24]byte
	_, _ = rand.Read(cidBytes[:])

	c := &Client{
		conn:       conn,
		dec:        json.NewDecoder(conn),
		clientID:   base64.StdEncoding.EncodeToString(cidBytes[:]),
		clientPub:  *pub,
		clientPriv: *priv,
	}

	if err := c.handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

// Close closes the underlying Unix socket.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Version returns the KeePassXC version reported during handshake.
func (c *Client) Version() string {
	return c.version
}

func randomNonce() ([24]byte, string) {
	var n [24]byte
	_, _ = rand.Read(n[:])
	return n, base64.StdEncoding.EncodeToString(n[:])
}

func (c *Client) sendRaw(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = c.conn.Write(data)
	return err
}

func (c *Client) handshake() error {
	_, nonceB64 := randomNonce()
	req := map[string]string{
		"action":    "change-public-keys",
		"publicKey": base64.StdEncoding.EncodeToString(c.clientPub[:]),
		"nonce":     nonceB64,
		"clientID":  c.clientID,
	}
	if err := c.sendRaw(req); err != nil {
		return fmt.Errorf("handshake send failed: %w", err)
	}

	_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var resp struct {
		Action    string `json:"action"`
		PublicKey string `json:"publicKey"`
		Success   string `json:"success"`
		Version   string `json:"version"`
		Error     string `json:"error"`
		ErrorCode string `json:"errorCode"`
	}
	if err := c.dec.Decode(&resp); err != nil {
		return fmt.Errorf("handshake read failed: %w", err)
	}
	if resp.Error != "" {
		return fmt.Errorf("KeePassXC handshake error (%s): %s", resp.ErrorCode, resp.Error)
	}
	rawPub, err := base64.StdEncoding.DecodeString(resp.PublicKey)
	if err != nil || len(rawPub) != 32 {
		return fmt.Errorf("invalid KeePassXC server publicKey")
	}
	copy(c.serverPub[:], rawPub)
	c.version = resp.Version
	return nil
}

func (c *Client) sendEncrypted(action string, payload any, readTimeout time.Duration) (map[string]any, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	nonce, nonceB64 := randomNonce()
	cipherText := box.Seal(nil, plain, &nonce, &c.serverPub, &c.clientPriv)

	envelope := map[string]any{
		"action":   action,
		"message":  base64.StdEncoding.EncodeToString(cipherText),
		"nonce":    nonceB64,
		"clientID": c.clientID,
	}
	if err := c.sendRaw(envelope); err != nil {
		return nil, fmt.Errorf("send %s failed: %w", action, err)
	}

	_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout))
	var resp struct {
		Action    string `json:"action"`
		Message   string `json:"message"`
		Nonce     string `json:"nonce"`
		Error     string `json:"error"`
		ErrorCode string `json:"errorCode"`
	}
	if err := c.dec.Decode(&resp); err != nil {
		return nil, fmt.Errorf("read %s response failed: %w", action, err)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("KeePassXC %s error (%s): %s", action, resp.ErrorCode, resp.Error)
	}
	if resp.Message == "" {
		return nil, fmt.Errorf("KeePassXC %s returned empty encrypted message", action)
	}

	rawCipher, err := base64.StdEncoding.DecodeString(resp.Message)
	if err != nil {
		return nil, fmt.Errorf("decode %s message: %w", action, err)
	}
	rawNonce, err := base64.StdEncoding.DecodeString(resp.Nonce)
	if err != nil || len(rawNonce) != 24 {
		return nil, fmt.Errorf("invalid %s response nonce", action)
	}
	var srvNonce [24]byte
	copy(srvNonce[:], rawNonce)

	decrypted, ok := box.Open(nil, rawCipher, &srvNonce, &c.serverPub, &c.clientPriv)
	if !ok {
		return nil, fmt.Errorf("failed to decrypt KeePassXC %s response", action)
	}

	var result map[string]any
	if err := json.Unmarshal(decrypted, &result); err != nil {
		return nil, fmt.Errorf("parse decrypted %s JSON: %w", action, err)
	}
	if errStr, _ := result["error"].(string); errStr != "" {
		return nil, fmt.Errorf("KeePassXC %s: %s", action, errStr)
	}
	return result, nil
}

// Associate initiates a new pairing with KeePassXC (KeePassXC shows a user confirmation dialog).
func (c *Client) Associate() (*Association, error) {
	idPub, _, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	idKey := base64.StdEncoding.EncodeToString(idPub[:])
	payload := map[string]string{
		"action": "associate",
		"key":    base64.StdEncoding.EncodeToString(c.clientPub[:]),
		"idKey":  idKey,
	}
	// Give user up to 60s to approve the association popup in KeePassXC
	res, err := c.sendEncrypted("associate", payload, 60*time.Second)
	if err != nil {
		return nil, err
	}
	idStr, _ := res["id"].(string)
	if idStr == "" {
		return nil, fmt.Errorf("KeePassXC associate succeeded without returning an ID")
	}
	return &Association{ID: idStr, IDKey: idKey}, nil
}

// TestAssociate verifies an existing saved Association without prompting the user.
func (c *Client) TestAssociate(assoc *Association) error {
	if assoc == nil || assoc.ID == "" || assoc.IDKey == "" {
		return fmt.Errorf("no KeePassXC association saved")
	}
	payload := map[string]string{
		"action": "test-associate",
		"id":     assoc.ID,
		"key":    assoc.IDKey,
	}
	res, err := c.sendEncrypted("test-associate", payload, 15*time.Second)
	if err != nil {
		return err
	}
	if okStr, _ := res["success"].(string); okStr != "true" {
		return fmt.Errorf("KeePassXC association rejected or database locked")
	}
	return nil
}

// GetLogins fetches matching credentials from KeePassXC for url (e.g. "ssh://10.0.0.1").
func (c *Client) GetLogins(assoc *Association, targetURL string) ([]LoginEntry, error) {
	if assoc == nil || assoc.ID == "" || assoc.IDKey == "" {
		return nil, fmt.Errorf("KeePassXC is not associated yet")
	}
	payload := map[string]any{
		"action": "get-logins",
		"url":    targetURL,
		"keys": []map[string]string{
			{"id": assoc.ID, "key": assoc.IDKey},
		},
	}
	res, err := c.sendEncrypted("get-logins", payload, 30*time.Second)
	if err != nil {
		return nil, err
	}
	rawEntries, _ := json.Marshal(res["entries"])
	var entries []LoginEntry
	if len(rawEntries) > 0 && string(rawEntries) != "null" {
		_ = json.Unmarshal(rawEntries, &entries)
	}
	return entries, nil
}

// LoadAssociation reads the saved KeePassXC pairing token from SQLite settings.
func LoadAssociation(store *storage.Store) (*Association, error) {
	if store == nil {
		return nil, fmt.Errorf("store is nil")
	}
	raw, err := store.GetSetting(associationSettingKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var a Association
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	if a.ID == "" || a.IDKey == "" {
		return nil, nil
	}
	return &a, nil
}

// SaveAssociation persists the KeePassXC pairing token in SQLite settings.
func SaveAssociation(store *storage.Store, a *Association) error {
	if store == nil {
		return fmt.Errorf("store is nil")
	}
	if a == nil {
		return store.SaveSetting(associationSettingKey, "")
	}
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return store.SaveSetting(associationSettingKey, string(data))
}

// BuildLookupURL builds the standard lookup URL for a PAC Host profile.
func BuildLookupURL(host *storage.Host) string {
	if host == nil {
		return ""
	}
	if strings.TrimSpace(host.KeePassXCURL) != "" {
		return strings.TrimSpace(host.KeePassXCURL)
	}
	scheme := string(host.Protocol)
	if scheme == "" {
		scheme = "ssh"
	}
	return fmt.Sprintf("%s://%s", scheme, host.Host)
}

// LookupHostCredentials connects to KeePassXC using the saved association (from SQLite or env/path)
// and resolves username + password for the given host.
func LookupHostCredentials(assoc *Association, host *storage.Host) (username, password string, err error) {
	if host == nil {
		return "", "", fmt.Errorf("host is nil")
	}
	if assoc == nil {
		return "", "", fmt.Errorf("KeePassXC not paired yet — click 'Pair KeePassXC' in host settings")
	}
	cl, err := Connect("")
	if err != nil {
		return "", "", err
	}
	defer cl.Close()

	if err := cl.TestAssociate(assoc); err != nil {
		return "", "", err
	}
	url := BuildLookupURL(host)
	entries, err := cl.GetLogins(assoc, url)
	if err != nil {
		return "", "", err
	}
	if len(entries) == 0 {
		return "", "", fmt.Errorf("no KeePassXC entry found for %s", url)
	}

	// Prefer entry matching host.Username if specified
	if strings.TrimSpace(host.Username) != "" {
		for _, e := range entries {
			if strings.EqualFold(e.Login, host.Username) {
				return e.Login, e.Password, nil
			}
		}
	}
	return entries[0].Login, entries[0].Password, nil
}
