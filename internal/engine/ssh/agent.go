package ssh

import (
	"fmt"
	"net"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// AgentKeyInfo describes a single key loaded in ssh-agent or KeePassXC SSH Agent.
type AgentKeyInfo struct {
	Fingerprint string
	Type        string
	Comment     string
}

// ListAgentKeys connects to the detected SSH Agent socket and enumerates loaded keys.
func ListAgentKeys() (string, []AgentKeyInfo, error) {
	sock := getSSHAgentSocket()
	if sock == "" {
		return "", nil, fmt.Errorf("SSH agent socket not found")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return sock, nil, err
	}
	defer conn.Close()

	cl := agent.NewClient(conn)
	keys, err := cl.List()
	if err != nil {
		return sock, nil, err
	}
	out := make([]AgentKeyInfo, 0, len(keys))
	for _, k := range keys {
		out = append(out, AgentKeyInfo{
			Fingerprint: ssh.FingerprintSHA256(k),
			Type:        k.Format,
			Comment:     k.Comment,
		})
	}
	return sock, out, nil
}

// PinnedAgentSigners returns a PublicKeysCallback that presents ONLY the agent key matching
// wantFingerprint (if non-empty), preventing "Too many authentication failures" on servers
// with low MaxAuthTries when many keys are loaded in ssh-agent / KeePassXC.
func PinnedAgentSigners(agentClient agent.ExtendedAgent, wantFingerprint string) func() ([]ssh.Signer, error) {
	want := strings.TrimSpace(wantFingerprint)
	return func() ([]ssh.Signer, error) {
		signers, err := agentClient.Signers()
		if err != nil || want == "" {
			return signers, err
		}
		for _, s := range signers {
			if ssh.FingerprintSHA256(s.PublicKey()) == want {
				return []ssh.Signer{s}, nil
			}
		}
		return nil, fmt.Errorf("pinned SSH agent key %s is not currently loaded in agent", want)
	}
}
