package worker

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/engine/sftp"
	"github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
	cryptoSsh "golang.org/x/crypto/ssh"
)

// SessionID returns the session ID reported by the isolated worker.
func (sp *SessionProcess) SessionID() string {
	return sp.ID
}

// StartWorkerSession launches a terminal session in an isolated `pac --worker=session` process.
// Falls back cleanly to in-process StartSessionWithBridge when a jumpClient is attached
// or if spawning the worker subprocess fails.
func StartWorkerSession(
	ctx context.Context,
	host *storage.Host,
	title string,
	logsDir string,
	bridge *pty.PTYBridge,
	jumpClient *cryptoSsh.Client,
	rows int,
	cols int,
) (*session.Session, error) {
	if jumpClient != nil || bridge == nil || bridge.Slave == nil ||
		host.Protocol == storage.ProtoRDP || host.Protocol == storage.ProtoVNC {
		return session.StartSessionWithBridge(ctx, host, title, logsDir, bridge, jumpClient)
	}

	if rows <= 0 {
		rows = 24
	}
	if cols <= 0 {
		cols = 80
	}

	sp, err := StartSessionProcess(ctx, host, title, logsDir, bridge.Slave, rows, cols)
	if err != nil {
		return nil, err
	}

	if title == "" {
		title = host.Name
	}

	sess := &session.Session{
		ID:        sp.ID,
		Host:      host,
		Title:     title,
		Notes:     host.Notes,
		PTY:       bridge,
		Worker:    sp,
		StartedAt: time.Now(),
	}

	sess.Tracker = sftp.NewDirectoryTracker(func(path string) {
		go func() {
			if cl := sess.GetSFTPClient(); cl != nil {
				cl.SetCurrentDir(path)
			}
			if sess.OnDirectoryChanged != nil {
				sess.OnDirectoryChanged(path)
			}
		}()
	})

	sp.OnExit = func(exitErr error) {
		if sess.OnExit != nil {
			sess.OnExit(exitErr)
		}
	}
	sp.OnDirectoryChanged = func(path string) {
		sess.Tracker.NotifyPath(path)
		if sess.OnDirectoryChanged != nil {
			sess.OnDirectoryChanged(path)
		}
	}
	sp.OnOSC52 = func(target, text string) {
		if session.GlobalClipboardHandler != nil {
			session.GlobalClipboardHandler(target, text)
		}
	}
	sp.OnRecordChanged = func(recording bool, path string) {
		sess.SetWorkerRecordingState(recording, path)
	}
	sp.OnHealthChanged = func(stalled bool, reason string) {
		if sess.OnHealthChanged != nil {
			sess.OnHealthChanged(stalled, reason)
		}
	}
	sp.OnCommandFinished = func(exitCode int) {
		if sess.OnCommandFinished != nil {
			sess.OnCommandFinished(exitCode)
		}
	}

	switch host.Protocol {
	case storage.ProtoLocal:
		initialDir := host.Notes
		if initialDir == "" {
			initialDir, _ = os.UserHomeDir()
		}
		sess.SFTPClient = sftp.NewLocalClient(initialDir)
		sess.Tracker.SetHomeDir(initialDir)

	case storage.ProtoSSH:
		if host.AutoSFTP {
			go func() {
				dialSFTPSSH := func() (*cryptoSsh.Client, error) {
					sftpCtx, sftpCancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer sftpCancel()
					cl, _, err := ssh.DialSSH(sftpCtx, host, nil)
					return cl, err
				}
				sftpSSHClient, sftpErr := dialSFTPSSH()
				if sftpErr != nil {
					log.Printf("[SFTP] Dedicated SSH connection failed for %s: %v", host.Name, sftpErr)
					return
				}
				sftpCl, err := sftp.NewClient(sftpSSHClient)
				if err != nil {
					log.Printf("[SFTP] SFTP subsystem unavailable for %s: %v", host.Name, err)
					_ = sftpSSHClient.Close()
					return
				}
				sftpCl.SetReconnectDialer(dialSFTPSSH)

				keepAliveSec := host.SSHKeepAliveInterval
				if keepAliveSec == 0 {
					keepAliveSec = 15
				}
				if keepAliveSec > 0 {
					sftpCl.StartKeepAlive(time.Duration(keepAliveSec) * time.Second)
				}
				log.Printf("[SFTP] Dedicated SFTP client established for %s (cwd: %s)", host.Name, sftpCl.CurrentDir())
				sess.AttachSFTPClient(sftpCl)
			}()
		}
	}

	log.Printf("[WORKER] Started isolated session worker pid=%d id=%s for %s", sp.cmd.Process.Pid, sp.ID, host.Name)
	return sess, nil
}
