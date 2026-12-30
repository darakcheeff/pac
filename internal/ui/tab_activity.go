package ui

import (
	"fmt"
	"time"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

// ActivityMonitorMode controls how background tab/pane notifications behave.
// Standard keeps PAC's signature blue/green highlight; Silence and Command add
// optional per-pane modes without replacing Standard.
type ActivityMonitorMode int

const (
	ActivityModeStandard ActivityMonitorMode = iota // Default: blue tab on settled output or BEL
	ActivityModeSilence                             // Notify when noisy output goes quiet for SilenceSec
	ActivityModeCommand                             // Notify on OSC 133;D command completion (+ exit code)
	ActivityModeOff                                 // Suppress background activity badges
)

// SetActivityMode configures the monitoring mode for a pane and clears transient alerts.
func (p *TerminalPane) SetActivityMode(mode ActivityMonitorMode, silenceSec int) {
	if p == nil {
		return
	}
	p.cancelPendingActivity()
	p.cancelSilenceTimer()
	p.ActivityMode = mode
	if silenceSec > 0 {
		p.SilenceTimeoutSec = silenceSec
	} else if p.SilenceTimeoutSec <= 0 {
		p.SilenceTimeoutSec = 30
	}
	p.HasSilenceAlert = false
	p.HasCommandAlert = false
	p.LastCommandFailed = false
}

func (p *TerminalPane) cancelSilenceTimer() {
	if p == nil {
		return
	}
	if p.silenceTimer != 0 {
		glib.SourceRemove(p.silenceTimer)
		p.silenceTimer = 0
	}
}

// scheduleSilenceCheck arms or resets the silence countdown after new output arrives.
func (p *TerminalPane) scheduleSilenceCheck(tv *TabView) {
	if p == nil || p.ActivityMode != ActivityModeSilence {
		return
	}
	p.cancelSilenceTimer()
	sec := p.SilenceTimeoutSec
	if sec <= 0 {
		sec = 30
	}
	p.silenceTimer = glib.TimeoutAdd(uint(sec)*1000, func() bool {
		p.silenceTimer = 0
		if p.TabItem == nil || tv.isPaneFocused(p) {
			return false
		}
		p.HasSilenceAlert = true
		p.HasUnreadActivity = true
		tv.UpdateTabTitle(p.TabItem)
		return false
	})
}

// clearActivityAlerts resets all unread/silence/command markers when the user focuses the pane.
func (p *TerminalPane) clearActivityAlerts() {
	if p == nil {
		return
	}
	p.cancelPendingActivity()
	p.cancelSilenceTimer()
	p.HasUnreadActivity = false
	p.HasSilenceAlert = false
	p.HasCommandAlert = false
	p.LastCommandFailed = false
}

// SetSessionStalled updates the pane's GtkOverlay spinner badge and tab's hourglass (⏳) icon.
func (tv *TabView) SetSessionStalled(sess *session.Session, stalled bool, reason string) {
	if tv == nil || sess == nil {
		return
	}
	for _, item := range tv.items {
		for _, pane := range item.Panes {
			if pane.Session == sess {
				pane.IsStalled = stalled
				pane.StallReason = reason
				if pane.StallOverlay != nil {
					if stalled {
						pane.StallOverlay.Show(reason)
					} else {
						pane.StallOverlay.Hide()
					}
				}
				tv.UpdateTabTitle(item)
				return
			}
		}
	}
}

// SetSessionCommandDone handles OSC 133;D command completion events from the worker/session.
func (tv *TabView) SetSessionCommandDone(sess *session.Session, exitCode int) {
	if tv == nil || sess == nil {
		return
	}
	for _, item := range tv.items {
		for _, pane := range item.Panes {
			if pane.Session == sess {
				if tv.isPaneFocused(pane) {
					return
				}
				if pane.ActivityMode == ActivityModeOff {
					return
				}
				// In Standard or Command mode, OSC 133 gives exact command completion
				pane.cancelPendingActivity()
				pane.HasCommandAlert = true
				pane.LastCommandFailed = (exitCode != 0)
				pane.HasUnreadActivity = true
				tv.UpdateTabTitle(item)
				return
			}
		}
	}
}

// buildActivityMonitorSubmenu creates the per-tab activity monitoring mode selector in the tab menu.
func (tv *TabView) buildActivityMonitorSubmenu(item *TabItem) *gtk.MenuItem {
	parent, _ := gtk.MenuItemNewWithLabel(i18n.T("Мониторинг активности", "Activity Monitor"))
	sub, _ := gtk.MenuNew()

	var targetPane *TerminalPane
	if item.FocusedPane != nil {
		targetPane = item.FocusedPane
	} else if len(item.Panes) > 0 {
		targetPane = item.Panes[0]
	}

	curMode := ActivityModeStandard
	curSilence := 30
	if targetPane != nil {
		curMode = targetPane.ActivityMode
		if targetPane.SilenceTimeoutSec > 0 {
			curSilence = targetPane.SilenceTimeoutSec
		}
	}

	addOption := func(label string, active bool, onSelect func()) {
		if active {
			label = "● " + label
		} else {
			label = "   " + label
		}
		mi, _ := gtk.MenuItemNewWithLabel(label)
		mi.Connect("activate", func() {
			onSelect()
			tv.UpdateTabTitle(item)
		})
		sub.Append(mi)
	}

	setAll := func(mode ActivityMonitorMode, sec int) {
		for _, p := range item.Panes {
			p.SetActivityMode(mode, sec)
		}
	}

	addOption(i18n.T("Стандартный (активность + OSC 133)", "Standard (activity + OSC 133)"), curMode == ActivityModeStandard, func() {
		setAll(ActivityModeStandard, 0)
	})
	for _, sec := range []int{15, 30, 60} {
		s := sec
		addOption(
			fmt.Sprintf(i18n.T("Тишина (%d сек) 🔔", "Silence (%ds) 🔔"), s),
			curMode == ActivityModeSilence && curSilence == s,
			func() { setAll(ActivityModeSilence, s) },
		)
	}
	addOption(i18n.T("Только завершение команды (OSC 133)", "Command finished only (OSC 133)"), curMode == ActivityModeCommand, func() {
		setAll(ActivityModeCommand, 0)
	})
	addOption(i18n.T("Выключен", "Off"), curMode == ActivityModeOff, func() {
		setAll(ActivityModeOff, 0)
	})

	parent.SetSubmenu(sub)
	return parent
}

// formatTabStatusPrefix computes compact status glyphs (📌 pin, ⏳ stalled, 🔔 silence, ❌/✅ OSC 133).
func formatTabStatusPrefix(item *TabItem) string {
	if item == nil {
		return ""
	}
	var prefix string
	if item.IsPinned {
		prefix += "📌 "
	}
	var anyStalled, anySilence, anyCmdFail, anyCmdOK bool
	for _, p := range item.Panes {
		if p.IsStalled {
			anyStalled = true
		}
		if p.HasSilenceAlert {
			anySilence = true
		}
		if p.HasCommandAlert {
			if p.LastCommandFailed {
				anyCmdFail = true
			} else {
				anyCmdOK = true
			}
		}
	}
	if anyStalled {
		prefix += "⏳ "
	}
	if anyCmdFail {
		prefix += "❌ "
	} else if anyCmdOK {
		prefix += "✅ "
	} else if anySilence {
		prefix += "🔔 "
	}
	return prefix
}

// Ensure time import is used cleanly for future extensions.
var _ = time.Second
