package ui

import (
	"log"

	"github.com/darakcheeff/pac/internal/engine/netmon"
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/gotk3/gotk3/glib"
)

// initNetworkMonitor starts the Linux AF_NETLINK monitor and subscribes the GUI to
// network availability transitions (without killing surviving TCP sessions on same-IP recovery).
func (app *AppWindow) initNetworkMonitor() {
	mon := netmon.Default()
	mon.Start()
	mon.Subscribe(func(ev netmon.Event) {
		glib.IdleAdd(func() {
			if !ev.Available {
				log.Printf("[NETMON] Local network link/route down; preserving active sessions")
				app.SetStatus(i18n.T("⏳ Сеть недоступна — ожидание восстановления (соединения сохраняются)…", "⏳ Network down — waiting for recovery (sessions preserved)…"))
				return
			}
			log.Printf("[NETMON] Local network available (%d local IPs)", len(ev.LocalIPs))
			app.SetStatus(i18n.T("Сеть восстановлена", "Network restored"))
		})
	})
}

// wireSessionHealth connects session stall/recovery events to the pane's GtkOverlay spinner
// badge and the tab's hourglass (⏳) indicator, plus peer health quorum reporting.
func (app *AppWindow) wireSessionHealth(sess *session.Session) {
	if sess == nil {
		return
	}
	remoteHost := ""
	if sess.Host != nil {
		remoteHost = sess.Host.Host
	}
	if sess.Host != nil && sess.Host.Protocol != "local" {
		netmon.Default().ReportHealthy(sess.ID, remoteHost)
	}

	sess.OnHealthChanged = func(stalled bool, reason string) {
		if stalled {
			netmon.Default().ReportStalled(sess.ID, remoteHost)
		} else {
			netmon.Default().ReportHealthy(sess.ID, remoteHost)
		}
		glib.IdleAdd(func() {
			app.TabView.SetSessionStalled(sess, stalled, reason)
		})
	}
}

// wireSessionCommandEvents connects OSC 133;D command completion events to the tab activity indicator.
func (app *AppWindow) wireSessionCommandEvents(sess *session.Session) {
	if sess == nil {
		return
	}
	sess.OnCommandFinished = func(exitCode int) {
		glib.IdleAdd(func() {
			app.TabView.SetSessionCommandDone(sess, exitCode)
		})
	}
}

func (app *AppWindow) unwireSessionHealth(sessionID string) {
	if sessionID != "" {
		netmon.Default().RemoveSession(sessionID)
	}
}

func (app *AppWindow) stopNetworkMonitor() {
	netmon.Default().Stop()
}
