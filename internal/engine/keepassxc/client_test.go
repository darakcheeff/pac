package keepassxc

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/darakcheeff/pac/internal/storage"
	"golang.org/x/crypto/nacl/box"
)

// startMockKeePassXCServer simulates KeePassXC's BrowserServer Unix socket with real NaCl encryption.
func startMockKeePassXCServer(t *testing.T, entriesByURL map[string][]LoginEntry) (string, func()) {
	t.Helper()
	sockPath := filepath.Join("/tmp", "kpxc-mock-"+t.Name()[len(t.Name())-6:]+".sock")
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	srvPub, srvPriv, _ := box.GenerateKey(rand.Reader)
	paired := make(map[string]string)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				dec := json.NewDecoder(c)
				var clientPub [32]byte
				for {
					var env map[string]any
					if err := dec.Decode(&env); err != nil {
						return
					}
					action, _ := env["action"].(string)
					if action == "change-public-keys" {
						rawPub, _ := base64.StdEncoding.DecodeString(env["publicKey"].(string))
						copy(clientPub[:], rawPub)
						resp := map[string]string{
							"action":    "change-public-keys",
							"publicKey": base64.StdEncoding.EncodeToString(srvPub[:]),
							"success":   "true",
							"version":   "2.7.9-mock",
						}
						b, _ := json.Marshal(resp)
						_, _ = c.Write(b)
						continue
					}

					rawCipher, _ := base64.StdEncoding.DecodeString(env["message"].(string))
					rawNonce, _ := base64.StdEncoding.DecodeString(env["nonce"].(string))
					var n [24]byte
					copy(n[:], rawNonce)
					plain, ok := box.Open(nil, rawCipher, &n, &clientPub, srvPriv)
					if !ok {
						return
					}
					var req map[string]any
					_ = json.Unmarshal(plain, &req)

					var reply map[string]any
					switch action {
					case "associate":
						idKey, _ := req["idKey"].(string)
						paired["pac-assoc-1"] = idKey
						reply = map[string]any{"action": "associate", "id": "pac-assoc-1", "hash": "deadbeef", "success": "true"}
					case "test-associate":
						id, _ := req["id"].(string)
						key, _ := req["key"].(string)
						if paired[id] == key && key != "" {
							reply = map[string]any{"action": "test-associate", "id": id, "success": "true"}
						} else {
							reply = map[string]any{"action": "test-associate", "success": "false", "error": "not associated"}
						}
					case "get-logins":
						u, _ := req["url"].(string)
						ents := entriesByURL[u]
						reply = map[string]any{"action": "get-logins", "count": len(ents), "entries": ents, "success": "true"}
					}

					var outNonce [24]byte
					_, _ = rand.Read(outNonce[:])
					replyBytes, _ := json.Marshal(reply)
					sealed := box.Seal(nil, replyBytes, &outNonce, &clientPub, srvPriv)
					outEnv := map[string]string{
						"action":  action,
						"message": base64.StdEncoding.EncodeToString(sealed),
						"nonce":   base64.StdEncoding.EncodeToString(outNonce[:]),
					}
					b, _ := json.Marshal(outEnv)
					_, _ = c.Write(b)
				}
			}(conn)
		}
	}()

	return sockPath, func() { _ = ln.Close(); _ = os.Remove(sockPath) }
}

func TestKeePassXCProtocol_FullHandshakeAssociateAndGetLogins(t *testing.T) {
	sock, stop := startMockKeePassXCServer(t, map[string][]LoginEntry{
		"ssh://172.50.20.4": {
			{Login: "root", Password: "wrong", Name: "Root"},
			{Login: "agy", Password: "ai2026", Name: "TestVM"},
		},
	})
	defer stop()

	t.Setenv("KEEPASSXC_BROWSER_SOCKET", sock)

	cl, err := Connect(sock)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if cl.Version() != "2.7.9-mock" {
		t.Fatalf("unexpected version: %q", cl.Version())
	}

	assoc, err := cl.Associate()
	if err != nil {
		t.Fatalf("Associate: %v", err)
	}
	if err := cl.TestAssociate(assoc); err != nil {
		t.Fatalf("TestAssociate: %v", err)
	}
	_ = cl.Close()

	// Verify LookupHostCredentials matches host.Username ("agy") over fresh connection
	u, p, err := LookupHostCredentials(assoc, &storage.Host{
		Protocol: storage.ProtoSSH,
		Host:     "172.50.20.4",
		Username: "agy",
	})
	if err != nil {
		t.Fatalf("LookupHostCredentials: %v", err)
	}
	if u != "agy" || p != "ai2026" {
		t.Fatalf("expected agy/ai2026, got %q/%q", u, p)
	}
}
