package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func TestPinnedAgentSigners_SelectsSingleKey(t *testing.T) {
	ring := agent.NewKeyring().(agent.ExtendedAgent)

	var targetFP string
	for i := 0; i < 6; i++ {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		if err := ring.Add(agent.AddedKey{PrivateKey: priv, Comment: "test-key"}); err != nil {
			t.Fatalf("agent.Add: %v", err)
		}
		if i == 4 {
			signer, _ := ssh.NewSignerFromKey(priv)
			targetFP = ssh.FingerprintSHA256(signer.PublicKey())
		}
	}

	// Unpinned returns all 6 keys
	allSigners, err := PinnedAgentSigners(ring, "")()
	if err != nil || len(allSigners) != 6 {
		t.Fatalf("expected 6 unpinned signers, got %d err=%v", len(allSigners), err)
	}

	// Pinned returns ONLY the 1 matching key (avoids MaxAuthTries exhaustion!)
	pinned, err := PinnedAgentSigners(ring, targetFP)()
	if err != nil || len(pinned) != 1 {
		t.Fatalf("expected exactly 1 pinned signer, got %d err=%v", len(pinned), err)
	}
	if gotFP := ssh.FingerprintSHA256(pinned[0].PublicKey()); gotFP != targetFP {
		t.Fatalf("fingerprint mismatch: want %s, got %s", targetFP, gotFP)
	}
}
