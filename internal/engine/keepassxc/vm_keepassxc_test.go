//go:build vmtest

package keepassxc_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/darakcheeff/pac/internal/engine/keepassxc"
	engineSSH "github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/storage"
	cryptoSsh "golang.org/x/crypto/ssh"
)

// TestVM_KeePassXC_RealBrowserProtocolAndSSH connects to a REAL running KeePassXC instance
// via its BrowserServer Unix socket, pairs via NaCl, fetches credentials for ssh://127.0.0.1,
// and authenticates to real sshd with host.Password == "" (UseKeePassXC == true).
func TestVM_KeePassXC_RealBrowserProtocolAndSSH(t *testing.T) {
	sock := keepassxc.FindSocketPath()
	if sock == "" {
		t.Fatalf("KeePassXC BrowserServer socket not found (is KeePassXC running with Browser Integration enabled?)")
	}
	t.Logf("[KPXC] Found real KeePassXC socket: %s", sock)

	cl, err := keepassxc.Connect(sock)
	if err != nil {
		t.Fatalf("Connect to real KeePassXC: %v", err)
	}
	t.Logf("[KPXC] Handshake OK with real KeePassXC version=%q", cl.Version())

	// Auto-approve KeePassXC's "New key association" popup on DISPLAY=:0 via xdotool
	stopApprover := make(chan struct{})
	go func() {
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopApprover:
				return
			case <-ticker.C:
				out, err := exec.Command("xdotool", "search", "--onlyvisible", "--name", "KeePassXC").Output()
				if err != nil {
					continue
				}
				lines := strings.Fields(string(out))
				for _, wid := range lines {
					nameBytes, _ := exec.Command("xdotool", "getwindowname", wid).Output()
					wname := strings.ToLower(string(nameBytes))
					if strings.Contains(wname, "access") || strings.Contains(wname, "confirm") || strings.Contains(wname, "associate") || strings.Contains(wname, "доступ") || strings.Contains(wname, "подтвер") || strings.Contains(wname, "ключ") {
						_ = exec.Command("xdotool", "windowactivate", "--sync", wid).Run()
						time.Sleep(150 * time.Millisecond)
						_ = exec.Command("xdotool", "type", "--window", wid, "pac-vm-test").Run()
						time.Sleep(100 * time.Millisecond)
						_ = exec.Command("xdotool", "key", "--window", wid, "Return").Run()
					}
				}
			}
		}
	}()

	assoc, err := cl.Associate()
	close(stopApprover)
	if err != nil {
		_ = cl.Close()
		t.Fatalf("Associate with real KeePassXC failed: %v", err)
	}
	t.Logf("[KPXC] Associate OK: id=%q", assoc.ID)

	if err := cl.TestAssociate(assoc); err != nil {
		_ = cl.Close()
		t.Fatalf("TestAssociate failed: %v", err)
	}
	_ = cl.Close()

	// Set runtime association and dial real sshd on 127.0.0.1:22 with EMPTY Password!
	keepassxc.SetRuntimeAssociation(assoc)
	defer keepassxc.SetRuntimeAssociation(nil)

	h := &storage.Host{
		ID:           "kpxc-vm-ssh",
		Name:         "KPXC-VM",
		Protocol:     storage.ProtoSSH,
		Host:         "127.0.0.1",
		Port:         22,
		Username:     "agy",
		AuthMethod:   storage.AuthPassword,
		Password:     "", // MUST come from real KeePassXC!
		UseKeePassXC: true,
		KeePassXCURL: "ssh://127.0.0.1",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sshCl, _, err := engineSSH.DialSSH(ctx, h, nil)
	if err != nil {
		t.Fatalf("DialSSH with real KeePassXC credentials failed: %v", err)
	}
	defer sshCl.Close()

	sess, err := sshCl.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	out, err := sess.CombinedOutput("id -un")
	_ = sess.Close()
	if err != nil || !strings.Contains(string(out), "agy") {
		t.Fatalf("unexpected SSH exec output: %q err=%v", string(out), err)
	}
	t.Logf("[KPXC] PASS: Real KeePassXC Browser Protocol -> DialSSH (empty password) -> id -un=%q", strings.TrimSpace(string(out)))
}

// TestVM_SSHAgent_SixKeysPinnedKeyAuth starts a real ssh-agent with 6 keys (5 dummy + 1 real)
// and proves SSHAgentKeyFingerprint authenticates cleanly with ONLY the pinned key.
func TestVM_SSHAgent_SixKeysPinnedKeyAuth(t *testing.T) {
	tmpDir := t.TempDir()
	agentSock := filepath.Join("/tmp", fmt.Sprintf("pac-agent-vm-%d.sock", time.Now().UnixNano()))
	_ = os.Remove(agentSock)

	agentCmd := exec.Command("ssh-agent", "-D", "-a", agentSock)
	if err := agentCmd.Start(); err != nil {
		t.Fatalf("start ssh-agent: %v", err)
	}
	defer func() {
		_ = agentCmd.Process.Kill()
		_ = agentCmd.Wait()
		_ = os.Remove(agentSock)
	}()

	// Wait for socket
	for i := 0; i < 30; i++ {
		if _, err := os.Stat(agentSock); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Setenv("SSH_AUTH_SOCK", agentSock)

	var targetPubLine string
	var targetFP string

	// Generate 6 keys, add all 6 to real ssh-agent; only key #6 is authorized in ~/.ssh/authorized_keys
	for i := 1; i <= 6; i++ {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		pemBlock, err := cryptoSsh.MarshalPrivateKey(priv, fmt.Sprintf("pac-key-%d", i))
		if err != nil {
			t.Fatalf("MarshalPrivateKey: %v", err)
		}
		keyFile := filepath.Join(tmpDir, fmt.Sprintf("id_ed25519_%d", i))
		if err := os.WriteFile(keyFile, pem.EncodeToMemory(pemBlock), 0600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		addCmd := exec.Command("ssh-add", keyFile)
		addCmd.Env = append(os.Environ(), "SSH_AUTH_SOCK="+agentSock)
		if out, err := addCmd.CombinedOutput(); err != nil {
			t.Fatalf("ssh-add key %d: %v (%s)", i, err, string(out))
		}
		if i == 6 {
			sshPub, _ := cryptoSsh.NewPublicKey(pub)
			targetFP = cryptoSsh.FingerprintSHA256(sshPub)
			targetPubLine = strings.TrimSpace(string(cryptoSsh.MarshalAuthorizedKey(sshPub))) + " pac-vm-test-key\n"
		}
	}

	// Verify ListAgentKeys sees all 6 keys
	gotSock, keys, err := engineSSH.ListAgentKeys()
	if err != nil || len(keys) != 6 {
		t.Fatalf("ListAgentKeys: sock=%q len=%d err=%v", gotSock, len(keys), err)
	}
	t.Logf("[AGENT] ListAgentKeys detected %d keys on %s", len(keys), gotSock)

	// Temporarily authorize key #6 for agy@127.0.0.1
	home, _ := os.UserHomeDir()
	sshDir := filepath.Join(home, ".ssh")
	_ = os.MkdirAll(sshDir, 0700)
	authKeysPath := filepath.Join(sshDir, "authorized_keys")
	origAuthKeys, origErr := os.ReadFile(authKeysPath)
	defer func() {
		if origErr != nil {
			_ = os.Remove(authKeysPath)
		} else {
			_ = os.WriteFile(authKeysPath, origAuthKeys, 0600)
		}
	}()
	_ = os.WriteFile(authKeysPath, append(append([]byte{}, origAuthKeys...), []byte(targetPubLine)...), 0600)

	// Dial real sshd with ONLY pinned key #6 (no Password, no KeyPath!)
	h := &storage.Host{
		ID:                     "agent-pin-test",
		Name:                   "AgentPinTest",
		Protocol:               storage.ProtoSSH,
		Host:                   "127.0.0.1",
		Port:                   22,
		Username:               "agy",
		AuthMethod:             storage.AuthAgent,
		SSHAgentKeyFingerprint: targetFP,
		SSHAgentForwarding:     true,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sshCl, _, err := engineSSH.DialSSH(ctx, h, nil)
	if err != nil {
		t.Fatalf("DialSSH with pinned agent key #6 failed: %v", err)
	}
	defer sshCl.Close()

	sess, err := sshCl.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	out, err := sess.CombinedOutput("id -un")
	_ = sess.Close()
	if err != nil || !strings.Contains(string(out), "agy") {
		t.Fatalf("unexpected output: %q err=%v", string(out), err)
	}
	t.Logf("[AGENT] PASS: 6-key ssh-agent + pinned key #6 (%s) authenticated cleanly -> id -un=%q", targetFP, strings.TrimSpace(string(out)))
}
