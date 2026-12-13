package ui

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/darakcheeff/pac/internal/engine/metrics"
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

// MetricsBar is a compact toggleable telemetry bar displaying CPU, RAM, Disk, and Load
// for the currently active SSH or Local terminal session (agentless).
type MetricsBar struct {
	Box   *gtk.Box
	Label *gtk.Label

	mu         sync.Mutex
	visible    bool
	activeSess *session.Session
	prevCPU    *metrics.CPUSample
	stopCh     chan struct{}
}

// NewMetricsBar creates the bottom metrics bar (hidden by default).
func NewMetricsBar() (*MetricsBar, error) {
	box, err := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 8)
	if err != nil {
		return nil, err
	}
	box.SetMarginStart(8)
	box.SetMarginEnd(8)
	box.SetMarginTop(2)
	box.SetMarginBottom(2)
	box.SetNoShowAll(true)

	label, err := gtk.LabelNew(i18n.T("📊 Метрики: нет активной сессии", "📊 Metrics: no active session"))
	if err != nil {
		return nil, err
	}
	label.SetHAlign(gtk.ALIGN_START)
	label.SetEllipsize(3) // PANGO_ELLIPSIZE_END
	box.PackStart(label, true, true, 0)
	label.Show()
	box.Hide()

	return &MetricsBar{
		Box:   box,
		Label: label,
	}, nil
}

// IsVisible reports whether the metrics bar is currently enabled/shown.
func (mb *MetricsBar) IsVisible() bool {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	return mb.visible
}

// SetVisible shows or hides the metrics bar and starts/stops the 3s polling loop accordingly.
func (mb *MetricsBar) SetVisible(show bool) {
	mb.mu.Lock()
	if mb.visible == show {
		mb.mu.Unlock()
		return
	}
	mb.visible = show
	if show {
		mb.prevCPU = nil
		stopCh := make(chan struct{})
		mb.stopCh = stopCh
		mb.mu.Unlock()

		mb.Box.Show()
		mb.Label.Show()
		go mb.pollLoop(stopCh)
		return
	}

	stopCh := mb.stopCh
	mb.stopCh = nil
	mb.prevCPU = nil
	mb.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	mb.Box.Hide()
}

// SetSession switches the session tracked by the metrics bar.
func (mb *MetricsBar) SetSession(sess *session.Session) {
	mb.mu.Lock()
	changed := mb.activeSess != sess
	mb.activeSess = sess
	if changed {
		mb.prevCPU = nil
	}
	visible := mb.visible
	mb.mu.Unlock()

	if visible && changed {
		go mb.pollOnce()
	}
}

// Close stops background polling cleanly.
func (mb *MetricsBar) Close() {
	mb.mu.Lock()
	stopCh := mb.stopCh
	mb.stopCh = nil
	mb.visible = false
	mb.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
}

func (mb *MetricsBar) pollLoop(stopCh chan struct{}) {
	mb.pollOnce()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			mb.pollOnce()
		}
	}
}

func (mb *MetricsBar) pollOnce() {
	mb.mu.Lock()
	if !mb.visible {
		mb.mu.Unlock()
		return
	}
	sess := mb.activeSess
	prevCPU := mb.prevCPU
	mb.mu.Unlock()

	if sess == nil {
		mb.setTextForSession(nil, i18n.T("📊 Метрики: нет активной сессии", "📊 Metrics: no active session"))
		return
	}

	var m *metrics.HostMetrics
	var nextCPU *metrics.CPUSample
	var err error

	if sess.SSHSession != nil && !sess.SSHSession.IsROSSSH() && sess.SSHSession.Client() != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		m, nextCPU, err = metrics.CollectSSH(ctx, sess.SSHSession.Client(), prevCPU)
		cancel()
	} else if sess.LocalSession != nil {
		m, nextCPU, err = metrics.CollectLocal(prevCPU)
	} else {
		mb.setTextForSession(sess, i18n.T("📊 Метрики недоступны для данного типа подключения", "📊 Metrics unavailable for this connection type"))
		return
	}

	mb.mu.Lock()
	stillActive := mb.visible && mb.activeSess == sess
	if stillActive && nextCPU != nil {
		mb.prevCPU = nextCPU
	}
	mb.mu.Unlock()

	if !stillActive {
		return
	}
	if err != nil || m == nil {
		mb.setTextForSession(sess, i18n.T("📊 Метрики: ожидание ответа...", "📊 Metrics: waiting for host..."))
		return
	}

	text := fmt.Sprintf("📊 CPU: %.1f%%  |  RAM: %d/%d MB (%.0f%%)  |  Disk /: %.1f/%.1f GB (%.0f%%)  |  Load: %s %s %s",
		m.CPUPercent,
		m.MemUsedMB, m.MemTotalMB, m.MemPercent,
		m.DiskUsedGB, m.DiskTotalGB, m.DiskPercent,
		m.Load1, m.Load5, m.Load15,
	)
	mb.setTextForSession(sess, text)
}

func (mb *MetricsBar) setTextForSession(sess *session.Session, text string) {
	glib.IdleAdd(func() {
		mb.mu.Lock()
		ok := mb.visible && mb.activeSess == sess
		mb.mu.Unlock()
		if ok && mb.Label != nil {
			mb.Label.SetText(text)
		}
	})
}
