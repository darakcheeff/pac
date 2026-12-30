package ui

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/darakcheeff/pac/internal/engine/pty"
	"github.com/darakcheeff/pac/internal/engine/rdp"
	"github.com/darakcheeff/pac/internal/engine/vnc"
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/darakcheeff/pac/internal/ui/vte"
	"github.com/darakcheeff/pac/internal/worker"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
	cryptoSsh "golang.org/x/crypto/ssh"
)

// handleSplitWithHost splits tab with ANY host profile (SSH, Local, Telnet, Serial, RDP, or VNC),
// enabling mixed-protocol split layouts inside a single tab.
func (app *AppWindow) handleSplitWithHost(tab *TabItem, host *storage.Host, vertical bool) {
	if tab == nil || host == nil {
		return
	}

	switch host.Protocol {
	case storage.ProtoRDP:
		app.splitWithEmbeddedRDP(tab, host, vertical)
	case storage.ProtoVNC:
		app.splitWithEmbeddedVNC(tab, host, vertical)
	default:
		app.splitWithTerminalHost(tab, host, vertical)
	}
}

func (app *AppWindow) splitWithTerminalHost(tab *TabItem, targetHost *storage.Host, vertical bool) {
	term, err := vte.NewTerminal()
	if err != nil {
		app.SetStatus(i18n.T("Ошибка создания VTE виджета: ", "Error creating VTE widget: ") + err.Error())
		return
	}
	slaveFile, err := term.SetupNativePTY()
	if err != nil {
		app.SetStatus(i18n.T("Ошибка инициализации PTY: ", "Error initializing PTY: ") + err.Error())
		return
	}
	if targetHost.FontName != "" {
		term.SetFont(targetHost.FontName)
	} else if app.settings.DefaultFont != "" {
		term.SetFont(app.settings.DefaultFont)
	}
	if targetHost.ColorScheme != "" {
		term.ApplyColorScheme(targetHost.ColorScheme)
	} else if app.settings.DefaultColorScheme != "" {
		term.ApplyColorScheme(app.settings.DefaultColorScheme)
	}

	bridge := pty.FromSlave(slaveFile)
	initRows, initCols := term.GetRowCount(), term.GetColumnCount()
	connectCtx, connectCancel := context.WithCancel(context.Background())
	placeholder := session.NewConnectingSession("", targetHost, targetHost.Name, targetHost.Notes, connectCancel)
	app.manager.Register(placeholder)

	if targetHost.Protocol != storage.ProtoLocal {
		term.FeedText("\x1b[1;36m" + i18n.Tf("[Подключение к %s...]", "[Connecting to %s...]", targetHost.Host) + "\x1b[0m\r\n")
	}

	if err := app.TabView.SplitActiveTab(tab, placeholder, term, vertical); err != nil {
		connectCancel()
		app.manager.Unregister(placeholder.ID)
		_ = bridge.Close()
		return
	}

	go func() {
		var jumpClient *cryptoSsh.Client
		if targetHost.ProxyJumpHost != "" {
			jumpClient = app.resolveJumpClient(targetHost)
		}
		newSess, err := worker.StartWorkerSession(connectCtx, targetHost, targetHost.Name, app.settings.DefaultLogsDir, bridge, jumpClient, initRows, initCols)
		glib.IdleAdd(func() {
			if placeholder.IsClosed() {
				if newSess != nil {
					go func() { _ = newSess.Close() }()
				} else {
					_ = bridge.Close()
				}
				return
			}
			if err != nil {
				_ = bridge.Close()
				app.setSessionDisconnected(placeholder, term, targetHost, targetHost.Name, err)
				return
			}
			app.manager.Detach(placeholder.ID)
			app.manager.Register(newSess)
			app.TabView.UpdateSessionForTerminal(term, newSess)
			app.setupSessionDirectorySync(newSess, term)
			app.wireSessionHealth(newSess)
			app.wireSessionCommandEvents(newSess)

			term.OnResize = func(rows, cols int) {
				newSess.Resize(rows, cols)
			}
			if r, c := term.GetRowCount(), term.GetColumnCount(); r > 0 && c > 0 {
				newSess.Resize(r, c)
			}
			app.attachSessionExitHandler(newSess, term, targetHost, targetHost.Name)
			app.wireSerialAutoBaud(newSess, targetHost, term)
			if app.settings.AutoRestoreSessions {
				app.SaveAllSessionState()
			}
		})
	}()
}

func (app *AppWindow) splitWithEmbeddedRDP(tab *TabItem, host *storage.Host, vertical bool) {
	sock, err := gtk.SocketNew()
	if err != nil {
		app.ShowError(i18n.T("Ошибка RDP сплита", "RDP Split Error"), err.Error())
		return
	}
	sock.SetHExpand(true)
	sock.SetVExpand(true)

	sess := &session.Session{
		ID:        fmt.Sprintf("rdp-%d", time.Now().UnixNano()),
		Host:      host,
		Title:     host.Name,
		Notes:     host.Notes,
		StartedAt: time.Now(),
	}
	app.manager.Register(sess)

	if err := app.TabView.SplitPaneWithWidget(tab, nil, sess, sock, vertical); err != nil {
		app.manager.Unregister(sess.ID)
		return
	}

	glib.IdleAdd(func() {
		xid := uint(sock.GetId())
		go func() {
			var jumpClient *cryptoSsh.Client
			if host.ProxyJumpHost != "" {
				jumpClient = app.resolveJumpClient(host)
			}
			rdpSess, err := rdp.ConnectRDP(context.Background(), host, xid, jumpClient)
			glib.IdleAdd(func() {
				if err != nil {
					log.Printf("[APP] Mixed RDP split error for %s: %v", host.Name, err)
					app.ShowError(i18n.T("Ошибка подключения RDP", "RDP Connection Error"), err.Error())
					return
				}
				sess.RDPSession = rdpSess
				app.SetStatus(i18n.Tf("Сплит RDP подключён: %s", "RDP split connected: %s", host.Name))
			})
		}()
	})
}

func (app *AppWindow) splitWithEmbeddedVNC(tab *TabItem, host *storage.Host, vertical bool) {
	sock, err := gtk.SocketNew()
	if err != nil {
		app.ShowError(i18n.T("Ошибка VNC сплита", "VNC Split Error"), err.Error())
		return
	}
	sock.SetHExpand(true)
	sock.SetVExpand(true)

	sess := &session.Session{
		ID:        fmt.Sprintf("vnc-%d", time.Now().UnixNano()),
		Host:      host,
		Title:     host.Name,
		Notes:     host.Notes,
		StartedAt: time.Now(),
	}
	app.manager.Register(sess)

	if err := app.TabView.SplitPaneWithWidget(tab, nil, sess, sock, vertical); err != nil {
		app.manager.Unregister(sess.ID)
		return
	}

	glib.IdleAdd(func() {
		xid := uint(sock.GetId())
		go func() {
			var jumpClient *cryptoSsh.Client
			if host.ProxyJumpHost != "" {
				jumpClient = app.resolveJumpClient(host)
			}
			vncSess, err := vnc.ConnectVNC(context.Background(), host, xid, jumpClient)
			glib.IdleAdd(func() {
				if err != nil {
					log.Printf("[APP] Mixed VNC split error for %s: %v", host.Name, err)
					app.ShowError(i18n.T("Ошибка подключения VNC", "VNC Connection Error"), err.Error())
					return
				}
				sess.VNCSession = vncSess
				app.SetStatus(i18n.Tf("Сплит VNC подключён: %s", "VNC split connected: %s", host.Name))
			})
		}()
	})
}

// ShowSplitHostPickerDialog opens a quick host picker to split the active tab with any host/protocol.
func (app *AppWindow) ShowSplitHostPickerDialog(tab *TabItem, vertical bool) {
	hosts, err := app.store.GetAllHosts()
	if err != nil || len(hosts) == 0 {
		return
	}

	dlg, err := gtk.DialogNew()
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.T("Разделить с хостом (любой протокол)", "Split with Host (Any Protocol)"))
	dlg.SetTransientFor(app.Window)
	dlg.SetDefaultSize(420, 380)
	dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	dlg.AddButton(i18n.T("Открыть в сплите", "Open in Split"), gtk.RESPONSE_OK)

	contentArea, _ := dlg.GetContentArea()
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	vbox.SetMarginTop(8)
	vbox.SetMarginBottom(8)
	vbox.SetMarginStart(10)
	vbox.SetMarginEnd(10)

	searchEntry, _ := gtk.SearchEntryNew()
	searchEntry.SetPlaceholderText(i18n.T("Фильтр хостов...", "Filter hosts..."))
	vbox.PackStart(searchEntry, false, false, 0)

	listBox, _ := gtk.ListBoxNew()
	scrolled, _ := gtk.ScrolledWindowNew(nil, nil)
	scrolled.SetPolicy(gtk.POLICY_AUTOMATIC, gtk.POLICY_AUTOMATIC)
	scrolled.SetShadowType(gtk.SHADOW_IN)
	scrolled.SetVExpand(true)
	scrolled.Add(listBox)
	vbox.PackStart(scrolled, true, true, 0)

	var filtered []storage.Host
	populate := func(q string) {
		listBox.GetChildren().Foreach(func(item interface{}) {
			if w, ok := item.(gtk.IWidget); ok {
				listBox.Remove(w)
			}
		})
		filtered = filtered[:0]
		for _, h := range hosts {
			entry := BuildHostSearchEntry(h)
			if q != "" && !MatchesHostFilter(entry, q, "all", "all") {
				continue
			}
			filtered = append(filtered, h)
			lbl, _ := gtk.LabelNew(fmt.Sprintf("[%s] %s (%s)", h.Protocol, h.Name, h.Host))
			lbl.SetXAlign(0)
			lbl.SetMarginTop(4)
			lbl.SetMarginBottom(4)
			lbl.SetMarginStart(6)
			listBox.Add(lbl)
		}
		listBox.ShowAll()
	}
	populate("")

	searchEntry.Connect("search-changed", func() {
		q, _ := searchEntry.GetText()
		populate(q)
	})
	listBox.Connect("row-activated", func() {
		dlg.Response(gtk.RESPONSE_OK)
	})

	contentArea.PackStart(vbox, true, true, 0)

	dlg.Connect("response", func(_ *gtk.Dialog, resp gtk.ResponseType) {
		if resp == gtk.RESPONSE_OK {
			if row := listBox.GetSelectedRow(); row != nil {
				idx := row.GetIndex()
				if idx >= 0 && idx < len(filtered) {
					hCopy := filtered[idx]
					app.handleSplitWithHost(tab, &hCopy, vertical)
				}
			}
		}
		dlg.Destroy()
	})
	dlg.ShowAll()
}
