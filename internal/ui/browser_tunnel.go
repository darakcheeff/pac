package ui

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	engineSSH "github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
	cryptoSsh "golang.org/x/crypto/ssh"
)

// OpenBrowserViaTunnel prompts for a target URL, starts a dedicated pure-Go SOCKS5
// proxy over an SSH connection to host, and launches an isolated browser routed through it.
func (app *AppWindow) OpenBrowserViaTunnel(host *storage.Host) {
	if host == nil || host.Protocol != storage.ProtoSSH {
		return
	}

	settingKey := "browser_tunnel_url_" + host.ID
	defaultURL := "http://127.0.0.1"
	if saved, err := app.store.GetSetting(settingKey); err == nil && saved != "" {
		defaultURL = saved
	}

	dlg, err := gtk.DialogNew()
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.Tf("Открыть браузер через туннель: %s", "Open Browser via Tunnel: %s", host.Name))
	dlg.SetTransientFor(app.Window)
	dlg.SetDefaultSize(460, 150)
	dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	dlg.AddButton(i18n.T("Открыть", "Open"), gtk.RESPONSE_OK)

	contentArea, _ := dlg.GetContentArea()
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 8)
	vbox.SetMarginTop(12)
	vbox.SetMarginBottom(12)
	vbox.SetMarginStart(12)
	vbox.SetMarginEnd(12)

	lbl, _ := gtk.LabelNew(i18n.T(
		"URL веб-интерфейса (доступного с удалённого сервера, напр. http://127.0.0.1:8080 или https://10.0.0.1):",
		"Target Web UI URL (reachable from remote host, e.g. http://127.0.0.1:8080 or https://10.0.0.1):",
	))
	lbl.SetXAlign(0)
	lbl.SetLineWrap(true)
	vbox.PackStart(lbl, false, false, 0)

	urlEntry, _ := gtk.EntryNew()
	urlEntry.SetText(defaultURL)
	urlEntry.SetActivatesDefault(true)
	vbox.PackStart(urlEntry, false, false, 0)
	contentArea.PackStart(vbox, true, true, 0)

	dlg.Connect("response", func(_ *gtk.Dialog, resp gtk.ResponseType) {
		targetURL, _ := urlEntry.GetText()
		targetURL = strings.TrimSpace(targetURL)
		dlg.Destroy()
		if resp != gtk.RESPONSE_OK || targetURL == "" {
			return
		}
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			targetURL = "http://" + targetURL
		}
		_ = app.store.SaveSetting(settingKey, targetURL)
		app.launchBrowserThroughSSH(host, targetURL)
	})
	dlg.ShowAll()
}

func (app *AppWindow) launchBrowserThroughSSH(host *storage.Host, targetURL string) {
	browserBin, browserKind := detectTunnelBrowser()
	if browserBin == "" {
		app.ShowError(
			i18n.T("Браузер не найден", "Browser Not Found"),
			i18n.T("Не найден поддерживаемый браузер (chromium, google-chrome, brave, firefox).", "No supported browser found (chromium, google-chrome, brave, firefox)."),
		)
		return
	}

	app.SetStatus(i18n.Tf("Поднятие SOCKS5-туннеля к %s...", "Starting SOCKS5 tunnel to %s...", host.Name))

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		var jumpClient *cryptoSsh.Client
		if host.ProxyJumpHost != "" {
			jumpClient = app.resolveJumpClient(host)
		}
		sshCl, _, err := engineSSH.DialSSH(ctx, host, jumpClient)
		if err != nil {
			if jumpClient != nil {
				_ = jumpClient.Close()
			}
			glib.IdleAdd(func() {
				app.SetStatus(i18n.T("Ошибка SOCKS5-туннеля: ", "SOCKS5 tunnel error: ") + err.Error())
				app.ShowError(i18n.T("Ошибка туннеля", "Tunnel Error"), err.Error())
			})
			return
		}

		proxy, err := engineSSH.StartSOCKS5(func(network, addr string) (net.Conn, error) {
			return sshCl.Dial(network, addr)
		})
		if err != nil {
			_ = sshCl.Close()
			if jumpClient != nil {
				_ = jumpClient.Close()
			}
			glib.IdleAdd(func() {
				app.ShowError(i18n.T("Ошибка SOCKS5-прокси", "SOCKS5 Proxy Error"), err.Error())
			})
			return
		}

		proxyAddr := proxy.Addr()
		profileDir, _ := os.MkdirTemp("", "pac-browser-tunnel-*")
		cmd := buildBrowserCommand(browserBin, browserKind, proxyAddr, profileDir, targetURL)

		log.Printf("[TUNNEL] Launching %s via socks5://%s -> %s (host=%s)", browserBin, proxyAddr, targetURL, host.Name)
		if err := cmd.Start(); err != nil {
			_ = proxy.Close()
			_ = sshCl.Close()
			if jumpClient != nil {
				_ = jumpClient.Close()
			}
			if profileDir != "" {
				_ = os.RemoveAll(profileDir)
			}
			glib.IdleAdd(func() {
				app.ShowError(i18n.T("Ошибка запуска браузера", "Browser Launch Error"), err.Error())
			})
			return
		}

		glib.IdleAdd(func() {
			app.SetStatus(i18n.Tf("🌐 Браузер открыт через %s (socks5://%s)", "🌐 Browser opened via %s (socks5://%s)", host.Name, proxyAddr))
		})

		// Keep SOCKS5 tunnel alive until the isolated browser exits, then clean up automatically
		_ = cmd.Wait()
		_ = proxy.Close()
		_ = sshCl.Close()
		if jumpClient != nil {
			_ = jumpClient.Close()
		}
		if profileDir != "" {
			_ = os.RemoveAll(profileDir)
		}
		log.Printf("[TUNNEL] Browser closed; SOCKS5 tunnel to %s stopped", host.Name)
	}()
}

func detectTunnelBrowser() (string, string) {
	chromiumCandidates := []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "brave-browser"}
	for _, bin := range chromiumCandidates {
		if path, err := exec.LookPath(bin); err == nil {
			return path, "chromium"
		}
	}
	if path, err := exec.LookPath("firefox"); err == nil {
		return path, "firefox"
	}
	return "", ""
}

func buildBrowserCommand(bin, kind, proxyAddr, profileDir, targetURL string) *exec.Cmd {
	if kind == "firefox" {
		if profileDir != "" {
			host, port, _ := net.SplitHostPort(proxyAddr)
			userJS := fmt.Sprintf(`user_pref("network.proxy.type", 1);
user_pref("network.proxy.socks", %q);
user_pref("network.proxy.socks_port", %s);
user_pref("network.proxy.socks_version", 5);
user_pref("network.proxy.socks_remote_dns", true);
`, host, port)
			_ = os.WriteFile(filepath.Join(profileDir, "user.js"), []byte(userJS), 0600)
		}
		return exec.Command(bin, "--no-remote", "--profile", profileDir, targetURL)
	}

	// Chromium-family: route all traffic AND DNS through the SOCKS5 tunnel in an isolated profile
	args := []string{
		"--proxy-server=socks5://" + proxyAddr,
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1",
		"--no-first-run",
		"--no-default-browser-check",
	}
	if profileDir != "" {
		args = append(args, "--user-data-dir="+profileDir)
	}
	args = append(args, targetURL)
	return exec.Command(bin, args...)
}
