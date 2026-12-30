package ui

import (
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/gotk3/gotk3/gtk"
)

// PaneStallOverlay wraps a terminal widget in a GtkOverlay with a compact non-intrusive
// top-right badge (spinner + status text + Reconnect button) shown when a host stalls or
// local network drops. It never resizes the VTE (zero SIGWINCH) and never writes to VTE buffer.
type PaneStallOverlay struct {
	Overlay      *gtk.Overlay
	Badge        *gtk.Box
	Spinner      *gtk.Spinner
	Label        *gtk.Label
	ReconnectBtn *gtk.Button
	onReconnect  func()
}

func NewPaneStallOverlay(child gtk.IWidget, onReconnect func()) *PaneStallOverlay {
	overlay, _ := gtk.OverlayNew()
	overlay.SetHExpand(true)
	overlay.SetVExpand(true)
	overlay.Add(child)

	badge, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 6)
	badge.SetHAlign(gtk.ALIGN_END)
	badge.SetVAlign(gtk.ALIGN_START)
	badge.SetMarginTop(8)
	badge.SetMarginEnd(14)
	badge.SetNoShowAll(true)
	if sc, err := badge.GetStyleContext(); err == nil {
		sc.AddClass("pac-stall-badge")
	}

	spinner, _ := gtk.SpinnerNew()
	spinner.SetSizeRequest(14, 14)
	badge.PackStart(spinner, false, false, 0)

	lbl, _ := gtk.LabelNew("")
	badge.PackStart(lbl, false, false, 0)

	reconnBtn, _ := gtk.ButtonNewWithLabel("↻")
	reconnBtn.SetTooltipText(i18n.T("Переподключить сейчас", "Reconnect now"))
	reconnBtn.SetRelief(gtk.RELIEF_NONE)
	badge.PackStart(reconnBtn, false, false, 0)

	overlay.AddOverlay(badge)

	pso := &PaneStallOverlay{
		Overlay:      overlay,
		Badge:        badge,
		Spinner:      spinner,
		Label:        lbl,
		ReconnectBtn: reconnBtn,
		onReconnect:  onReconnect,
	}

	reconnBtn.Connect("clicked", func() {
		if pso.onReconnect != nil {
			pso.onReconnect()
		}
	})

	return pso
}

// Show displays the stall badge with a localized message for the given reason.
func (p *PaneStallOverlay) Show(reason string) {
	if p == nil || p.Badge == nil {
		return
	}
	var msg string
	switch reason {
	case "waiting_network":
		msg = i18n.T("Ожидание сети (соединение сохраняется)…", "Waiting for network (keeping session)…")
	case "ip_changed":
		msg = i18n.T("Сменился локальный IP, переподключение…", "Local IP changed, reconnecting…")
	default:
		msg = i18n.T("Хост не отвечает…", "Host not responding…")
	}
	p.Label.SetText(msg)
	p.Spinner.Start()
	p.Spinner.Show()
	p.Label.Show()
	p.ReconnectBtn.Show()
	p.Badge.Show()
}

// Hide clears and hides the stall badge when connectivity recovers.
func (p *PaneStallOverlay) Hide() {
	if p == nil || p.Badge == nil {
		return
	}
	p.Spinner.Stop()
	p.Badge.Hide()
}
