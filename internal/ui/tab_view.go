package ui

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/darakcheeff/pac/internal/ui/vte"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

// toPaned safely casts an IWidget to *gtk.Paned
func toPaned(iw gtk.IWidget) *gtk.Paned {
	if iw == nil {
		return nil
	}
	if p, ok := iw.(*gtk.Paned); ok {
		return p
	}
	return &gtk.Paned{
		Bin: gtk.Bin{
			Container: gtk.Container{
				Widget: *iw.ToWidget(),
			},
		},
	}
}

// toContainer safely casts an IWidget to *gtk.Container
func toContainer(iw gtk.IWidget) *gtk.Container {
	if iw == nil {
		return nil
	}
	if c, ok := iw.(*gtk.Container); ok {
		return c
	}
	return &gtk.Container{
		Widget: *iw.ToWidget(),
	}
}

// removeWidgetFromParent detaches a widget from its parent container, if any
func removeWidgetFromParent(iw gtk.IWidget) {
	if iw == nil {
		return
	}
	w := iw.ToWidget()
	parent, err := w.GetParent()
	if err == nil && parent != nil {
		c := toContainer(parent)
		c.Remove(w)
	}
}

// areWidgetsEqual compares two IWidgets by underlying GObject pointer
func areWidgetsEqual(w1, w2 gtk.IWidget) bool {
	if w1 == nil || w2 == nil {
		return w1 == w2
	}
	return w1.ToWidget().GObject == w2.ToWidget().GObject
}

func (tv *TabView) getTabByPageWidget(page *gtk.Widget) *TabItem {
	if page == nil {
		return nil
	}
	for _, item := range tv.items {
		if areWidgetsEqual(item.ContentBox, page) {
			return item
		}
	}
	return nil
}

// TerminalPane represents an individual terminal pane inside a tab
type TerminalPane struct {
	Session             *session.Session
	Terminal            *vte.Terminal
	Box                 *gtk.Box
	Search              *SearchBar
	StallOverlay        *PaneStallOverlay
	TabItem             *TabItem
	ParentSessionID     string
	SplitDirection      string
	HasUnreadActivity   bool
	HasUnsavedChanges   bool
	IsStalled           bool
	StallReason         string
	ActivityMode        ActivityMonitorMode
	SilenceTimeoutSec   int
	silenceTimer        glib.SourceHandle
	HasSilenceAlert     bool
	HasCommandAlert     bool
	LastCommandFailed   bool
	hoverFocusSent      bool
	ignoreActivityUntil time.Time
	lastScreenText      string
	hasPendingActivity  bool
	activityTimer       *time.Timer
	activityGen         uint64
}

func (p *TerminalPane) cancelPendingActivity() {
	if p == nil {
		return
	}
	p.hasPendingActivity = false
	p.activityGen++
	if p.activityTimer != nil {
		p.activityTimer.Stop()
		p.activityTimer = nil
	}
}

func (p *TerminalPane) scheduleActivitySettle(tv *TabView, settleDelay time.Duration) {
	if p == nil || p.TabItem == nil {
		return
	}
	if p.activityTimer != nil {
		p.activityTimer.Stop()
		p.activityTimer = nil
	}
	p.activityGen++
	gen := p.activityGen
	p.activityTimer = time.AfterFunc(settleDelay, func() {
		glib.IdleAdd(func() {
			if p == nil || p.TabItem == nil || p.activityGen != gen || !p.hasPendingActivity || tv.isPaneFocused(p) {
				return
			}
			stillPresent := false
			for _, existing := range p.TabItem.Panes {
				if existing == p {
					stillPresent = true
					break
				}
			}
			if !stillPresent {
				return
			}
			p.hasPendingActivity = false
			p.activityTimer = nil
			if !p.HasUnreadActivity {
				p.HasUnreadActivity = true
				tv.UpdateTabTitle(p.TabItem)
			}
		})
	})
}

// SuppressActivityFor temporarily suppresses false-positive unread activity (e.g. after focus-out \x1b[O, resize SIGWINCH, or restore)
func (p *TerminalPane) SuppressActivityFor(d time.Duration) {
	if p == nil {
		return
	}
	until := time.Now().Add(d)
	if until.After(p.ignoreActivityUntil) {
		p.ignoreActivityUntil = until
	}
	if p.Terminal != nil {
		p.lastScreenText = strings.TrimSpace(p.Terminal.GetVisibleCleanText())
	}
}

const (
	// Dark theme tab colors (vibrant, bright against dark tabs)
	ColorDarkTabAlive    = "#2ec27e"
	ColorDarkTabActivity = "#3584e4"
	ColorDarkTabDead     = "#e01b24"
	ColorDarkTabSep      = "#ffffff"

	// Light theme tab colors (deep, rich, saturated, high-contrast against light tabs)
	ColorLightTabAlive    = "#0e7039" // Saturated deep green
	ColorLightTabActivity = "#1251a3" // Saturated deep royal blue
	ColorLightTabDead     = "#b31b24" // Saturated deep crimson red
	ColorLightTabSep      = "#2e3436" // Dark charcoal separator
)

// TabItem represents one open session tab inside the notebook (can hold multiple split panes)
type TabItem struct {
	ID             string
	Session        *session.Session
	Label          *gtk.Label
	TabBox         *gtk.Box
	CloseBtn       *gtk.Button
	EventBox       *gtk.EventBox
	ContentBox     *gtk.Box
	Panes          []*TerminalPane
	FocusedPane    *TerminalPane
	IsPinned       bool
	TargetTabIndex int
	DetachedWindow *gtk.Window
	DetachedWinBox *gtk.Box
}

// TabView manages notebook tabs and terminal splits
type TabView struct {
	Notebook               *gtk.Notebook
	IsDark                 bool
	items                  []*TabItem
	lastActiveSession      *session.Session
	plusContent            *gtk.Box
	plusBtn                *gtk.Button
	plusEventBox           *gtk.EventBox
	hasPlusTab             bool
	lastPlusClick          time.Time
	isClosingTab           bool
	isReordering           bool
	OnTabChanged           func(sess *session.Session)
	OnTabClosed            func(sess *session.Session)
	OnTabReordered         func()
	OnSplitRequested         func(sess *session.Session, vertical bool)
	OnSplitWithHostRequested func(tab *TabItem, host *storage.Host, vertical bool)
	OnOpenBrowserTunnel      func(host *storage.Host)
	OnDuplicateRequested     func(sess *session.Session)
	OnDisconnectRequested  func(sess *session.Session, term *vte.Terminal)
	OnReconnectRequested   func(sess *session.Session)
	OnToggleNotesRequested func()
	OnFindRequested        func(item *TabItem)
	OnEditHostRequested    func(host *storage.Host)
	OnSaveLogRequested         func(sess *session.Session)
	OnToggleRecordingRequested func(sess *session.Session)
	OnNewConnection            func()
	OnNewLocalTerminal     func()
	OnClusterAdmin         func()
}


func (tv *TabView) isPaneFocused(pane *TerminalPane) bool {
	if pane == nil || pane.TabItem == nil {
		return false
	}
	curTab := tv.GetCurrentTab()
	if curTab != pane.TabItem {
		return false
	}
	if len(pane.TabItem.Panes) <= 1 {
		return true
	}
	return pane.TabItem.FocusedPane == pane
}

func (tv *TabView) getPaneColor(p *TerminalPane) string {
	isDead := false
	if p != nil {
		isDead = (p.Terminal != nil && p.Terminal.IsDisconnected()) || (p.Session != nil && p.Session.IsClosed())
	}
	if tv.IsDark {
		if isDead {
			return ColorDarkTabDead
		}
		if p != nil && p.HasUnreadActivity {
			return ColorDarkTabActivity
		}
		return ColorDarkTabAlive
	}
	if isDead {
		return ColorLightTabDead
	}
	if p != nil && p.HasUnreadActivity {
		return ColorLightTabActivity
	}
	return ColorLightTabAlive
}

func (tv *TabView) getSepColor() string {
	if tv.IsDark {
		return ColorDarkTabSep
	}
	return ColorLightTabSep
}

// SetTheme updates TabView theme mode and refreshes all tab titles
func (tv *TabView) SetTheme(isDark bool) {
	tv.IsDark = isDark
	for _, item := range tv.items {
		tv.UpdateTabTitle(item)
		tv.UpdatePaneBorders(item)
	}
}

// UpdatePaneBorders applies or removes visual highlight borders around split panes
func (tv *TabView) UpdatePaneBorders(item *TabItem) {
	if item == nil {
		return
	}

	// If the tab has 0 or 1 pane, no split border is needed
	if len(item.Panes) <= 1 {
		for _, p := range item.Panes {
			if p != nil && p.Box != nil {
				if sc, err := p.Box.GetStyleContext(); err == nil && sc != nil {
					sc.RemoveClass("split-active")
					sc.RemoveClass("split-inactive")
				}
			}
		}
		return
	}

	// Tab has 2 or more panes: highlight the active one, mark others as inactive
	activePane := item.FocusedPane
	if activePane == nil && len(item.Panes) > 0 {
		activePane = item.Panes[0]
	}

	for _, p := range item.Panes {
		if p == nil || p.Box == nil {
			continue
		}
		sc, err := p.Box.GetStyleContext()
		if err != nil || sc == nil {
			continue
		}
		if p == activePane {
			sc.AddClass("split-active")
			sc.RemoveClass("split-inactive")
		} else {
			sc.RemoveClass("split-active")
			sc.AddClass("split-inactive")
		}
	}
}

func (tv *TabView) getPaneTitle(p *TerminalPane) string {
	if p == nil {
		return "Terminal"
	}
	title := "Terminal"
	if p.Session != nil && p.Session.Title != "" {
		title = p.Session.Title
	} else if p.Session != nil && p.Session.Host != nil && p.Session.Host.Name != "" {
		title = p.Session.Host.Name
	}
	if p.Session != nil && p.Session.IsRecording() {
		return "⏺ " + title
	}
	return title
}

// GetTabTitle returns the full title for a tab item (compound if multiple panes)
func (tv *TabView) GetTabTitle(item *TabItem) string {
	if item == nil {
		return ""
	}
	if len(item.Panes) == 0 {
		if item.Session != nil && item.Session.Title != "" {
			return item.Session.Title
		}
		return "Terminal"
	}
	var plainParts []string
	for _, p := range item.Panes {
		plainParts = append(plainParts, tv.getPaneTitle(p))
	}
	return strings.Join(plainParts, " + ")
}

// UpdateTabTitle formats tab title with each session colored individually according to state
func (tv *TabView) UpdateTabTitle(item *TabItem) {
	if item == nil || item.Label == nil {
		return
	}

	if len(item.Panes) == 0 {
		title := "Terminal"
		if item.Session != nil && item.Session.Title != "" {
			title = item.Session.Title
		}
		aliveColor := ColorDarkTabAlive
		if !tv.IsDark {
			aliveColor = ColorLightTabAlive
		}
		item.Label.SetMarkup(fmt.Sprintf(`<span foreground="%s">%s</span>`, aliveColor, glib.MarkupEscapeText(title)))
		return
	}

	var parts []string
	var plainParts []string
	for _, p := range item.Panes {
		pTitle := tv.getPaneTitle(p)
		plainParts = append(plainParts, pTitle)
		color := tv.getPaneColor(p)
		escaped := glib.MarkupEscapeText(pTitle)
		parts = append(parts, fmt.Sprintf(`<span foreground="%s">%s</span>`, color, escaped))
	}

	sep := fmt.Sprintf(` <span foreground="%s" weight="bold">+</span> `, tv.getSepColor())
	prefix := formatTabStatusPrefix(item)
	fullMarkup := glib.MarkupEscapeText(prefix) + strings.Join(parts, sep)
	item.Label.SetMarkup(fullMarkup)

	plainTitle := prefix + strings.Join(plainParts, " + ")
	if tv.Notebook != nil && item.ContentBox != nil && tv.Notebook.PageNum(item.ContentBox) >= 0 {
		tv.Notebook.SetMenuLabelText(item.ContentBox, plainTitle)
	}
}

// UpdateTabTitleForSession updates title of the tab holding the session
func (tv *TabView) UpdateTabTitleForSession(sess *session.Session) {
	if sess == nil {
		return
	}
	for _, item := range tv.items {
		for _, pane := range item.Panes {
			if pane.Session == sess {
				tv.UpdateTabTitle(item)
			tv.UpdatePaneBorders(item)
				return
			}
		}
	}
}

// NewTabView initializes the GTK Notebook tab manager
func NewTabView() (*TabView, error) {
	nb, err := gtk.NotebookNew()
	if err != nil {
		return nil, err
	}
	nb.SetScrollable(true)
	nb.SetShowBorder(true)
	nb.SetShowTabs(true)
	nb.PopupEnable()

	tv := &TabView{
		Notebook: nb,
		items:    make([]*TabItem, 0),
		IsDark:   true,
	}

	tv.initPlusTab()

	nb.AddEvents(int(gdk.SCROLL_MASK | gdk.SMOOTH_SCROLL_MASK))
	nb.Connect("scroll-event", func(_ *gtk.Notebook, event *gdk.Event) bool {
		return tv.handleTabScroll(event, true)
	})

	nb.Connect("page-reordered", func(_ *gtk.Notebook, child *gtk.Widget, pageNum uint) {
		if tv.isReordering {
			return
		}
		tv.SyncItemsWithNotebook()
		if tv.OnTabReordered != nil {
			tv.OnTabReordered()
		}
	})

	nb.Connect("switch-page", func(_ *gtk.Notebook, page *gtk.Widget, pageNum uint) {
		if tv.plusContent != nil && tv.hasPlusTab {
			plusIdx := tv.Notebook.PageNum(tv.plusContent)
			if plusIdx >= 0 && int(pageNum) == plusIdx {
				// Plus tab was navigated to (e.g. by GTK removing a prior tab or keyboard nav).
				// Do NOT automatically create a new terminal here!
				glib.IdleAdd(func() {
					if len(tv.items) > 0 {
						target := len(tv.items) - 1
						if target >= 0 {
							tv.Notebook.SetCurrentPage(target)
						}
					}
				})
				return
			}
		}

		// Resolve the newly activated tab (page is the child widget being switched to)
		item := tv.getTabByPageWidget(page)
		if item == nil && int(pageNum) >= 0 && int(pageNum) < len(tv.items) {
			item = tv.items[pageNum]
		}
		if tv.lastActiveSession != nil {
			for _, otherItem := range tv.items {
				if otherItem == item {
					continue
				}
				for _, p := range otherItem.Panes {
					if p.Session == tv.lastActiveSession {
						for _, prevPane := range otherItem.Panes {
							prevPane.SuppressActivityFor(450 * time.Millisecond)
						}
						break
					}
				}
			}
		}
		if item != nil {
			targetPane := item.FocusedPane
			if targetPane == nil && len(item.Panes) > 0 {
				targetPane = item.Panes[0]
			}
			if targetPane != nil {
				targetPane.cancelPendingActivity()
				targetPane.HasUnreadActivity = false
			}
			tv.UpdateTabTitle(item)
			tv.UpdatePaneBorders(item)

			if targetPane != nil {
				tv.lastActiveSession = targetPane.Session
				if tv.OnTabChanged != nil {
					tv.OnTabChanged(targetPane.Session)
				}
				glib.IdleAdd(func() {
					if targetPane.Terminal != nil {
						targetPane.Terminal.GrabFocus()
					} else if targetPane.Box != nil {
						targetPane.Box.GrabFocus()
					}
				})
			}
		} else {
			tv.lastActiveSession = nil
			if tv.OnTabChanged != nil {
				tv.OnTabChanged(nil)
			}
		}
	})

	return tv, nil
}

// triggerNewLocalTerminal executes OnNewLocalTerminal with a debounce to prevent double-clicks
func (tv *TabView) triggerNewLocalTerminal() {
	now := time.Now()
	if now.Sub(tv.lastPlusClick) < 300*time.Millisecond {
		return
	}
	tv.lastPlusClick = now
	if tv.OnNewLocalTerminal != nil {
		tv.OnNewLocalTerminal()
	}
}

// initPlusTab creates the browser-style '+' new tab button that sits immediately to the right of open tabs
func (tv *TabView) initPlusTab() {
	plusBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	plusBox.SetHExpand(false)
	plusBox.SetVExpand(false)

	eventBox, _ := gtk.EventBoxNew()
	eventBox.SetEvents(int(gdk.BUTTON_PRESS_MASK | gdk.BUTTON_RELEASE_MASK))

	btnPlus, _ := gtk.ButtonNewFromIconName("list-add-symbolic", gtk.ICON_SIZE_MENU)
	btnPlus.SetRelief(gtk.RELIEF_NONE)
	btnPlus.SetTooltipText(i18n.T("Создать новую вкладку (Локальный терминал)", "Create new tab (Local Terminal)"))
	btnPlus.SetMarginStart(0)
	btnPlus.SetMarginEnd(0)
	btnPlus.SetMarginTop(0)
	btnPlus.SetMarginBottom(0)

	btnPlus.Connect("clicked", func() {
		tv.triggerNewLocalTerminal()
	})

	eventBox.Connect("button-press-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		btnEvent := gdk.EventButtonNewFromEvent(event)
		if btnEvent.Button() == gdk.BUTTON_PRIMARY {
			tv.triggerNewLocalTerminal()
			return true
		}
		return false
	})

	eventBox.Add(btnPlus)
	eventBox.ShowAll()

	tv.plusContent = plusBox
	tv.plusBtn = btnPlus
	tv.plusEventBox = eventBox
	tv.hasPlusTab = true

	tv.Notebook.AppendPage(plusBox, eventBox)
	tv.Notebook.SetTabReorderable(plusBox, false)
	tv.Notebook.SetTabDetachable(plusBox, false)
	tv.Notebook.SetMenuLabelText(plusBox, "")
}


// createPane constructs a TerminalPane with its search bar and event listeners
func (tv *TabView) createPane(item *TabItem, sess *session.Session, term *vte.Terminal) *TerminalPane {
	box, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	box.SetHExpand(true)
	box.SetVExpand(true)
	if sc, err := box.GetStyleContext(); err == nil && sc != nil {
		sc.AddClass("split-pane")
	}

	searchBar, _ := NewSearchBar()
	searchBar.SetActiveTerminal(term)

	box.PackStart(searchBar.Box, false, false, 0)

	termHBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 0)
	termHBox.SetHExpand(true)
	termHBox.SetVExpand(true)
	termHBox.PackStart(term.Widget, true, true, 0)
	if scrollbar := term.CreateScrollbar(); scrollbar != nil {
		termHBox.PackEnd(scrollbar, false, false, 0)
	}
	pane := &TerminalPane{
		Session:             sess,
		Terminal:            term,
		Box:                 box,
		Search:              searchBar,
		TabItem:             item,
		HasUnsavedChanges:   true,
		SilenceTimeoutSec:   30,
		ignoreActivityUntil: time.Now().Add(1500 * time.Millisecond),
	}

	stallOverlay := NewPaneStallOverlay(termHBox, func() {
		if tv.OnReconnectRequested != nil && pane.Session != nil {
			tv.OnReconnectRequested(pane.Session)
		}
	})
	pane.StallOverlay = stallOverlay
	box.PackStart(stallOverlay.Overlay, true, true, 0)

	term.OnContentsChanged = func() {
		if pane == nil || pane.TabItem == nil {
			return
		}
		if tv.isPaneFocused(pane) {
			// Active (green) pane: mark dirty for delta session save without heavy text extraction
			pane.HasUnsavedChanges = true
			return
		}
		if pane.ActivityMode == ActivityModeOff {
			pane.HasUnsavedChanges = true
			return
		}
		// Unfocused pane: ignore TUI redraws caused by focus-out (\x1b[O), resize (SIGWINCH), or initial restore
		if time.Now().Before(pane.ignoreActivityUntil) {
			if pane.Terminal != nil {
				pane.lastScreenText = strings.TrimSpace(pane.Terminal.GetVisibleCleanText())
			}
			return
		}
		if pane.ActivityMode == ActivityModeSilence {
			pane.HasUnsavedChanges = true
			pane.HasSilenceAlert = false
			pane.scheduleSilenceCheck(tv)
			return
		}
		if pane.ActivityMode == ActivityModeCommand {
			// Command-only mode waits for OSC 133;D events
			pane.HasUnsavedChanges = true
			return
		}
		// Verify visible screen text actually changed (filters out pure ANSI cursor/attribute/status redraws in idle TUIs)
		if pane.Terminal != nil {
			vis := strings.TrimSpace(pane.Terminal.GetVisibleCleanText())
			if !pane.hasPendingActivity {
				if vis == pane.lastScreenText {
					return
				}
				pane.lastScreenText = vis
				pane.HasUnsavedChanges = true
				pane.hasPendingActivity = true
			} else {
				pane.lastScreenText = vis
				pane.HasUnsavedChanges = true
			}
		} else {
			pane.HasUnsavedChanges = true
			pane.hasPendingActivity = true
		}
		if !pane.HasUnreadActivity {
			pane.scheduleActivitySettle(tv, 2500*time.Millisecond)
		}
	}

	term.OnBell = func() {
		if pane == nil || pane.TabItem == nil || tv.isPaneFocused(pane) || time.Now().Before(pane.ignoreActivityUntil) {
			return
		}
		pane.cancelPendingActivity()
		if !pane.HasUnreadActivity {
			pane.HasUnreadActivity = true
			tv.UpdateTabTitle(pane.TabItem)
		}
	}

	// Focus and click handling
	term.Widget.Connect("button-press-event", func(_ *glib.Object, event *gdk.Event) bool {
		btnEvent := gdk.EventButtonNewFromEvent(event)
		curSess := pane.Session
		wasFocused := pane.TabItem != nil && pane.TabItem.FocusedPane == pane
		if pane.TabItem != nil {
			if pane.TabItem.FocusedPane != nil && pane.TabItem.FocusedPane != pane {
				pane.TabItem.FocusedPane.SuppressActivityFor(450 * time.Millisecond)
			}
			pane.TabItem.FocusedPane = pane
			tv.UpdatePaneBorders(pane.TabItem)
		}
		pane.clearActivityAlerts()
		if pane.TabItem != nil {
			tv.UpdateTabTitle(pane.TabItem)
		}
		if (!wasFocused || tv.lastActiveSession != curSess) && tv.OnTabChanged != nil {
			tv.lastActiveSession = curSess
			tv.OnTabChanged(curSess)
		}
		if btnEvent.Button() == gdk.BUTTON_SECONDARY {
			tv.showTerminalContextMenu(pane, btnEvent.Time())
			return true
		}
		return false
	})

	term.Widget.Connect("focus-in-event", func() {
		curSess := pane.Session
		wasFocused := pane.TabItem != nil && pane.TabItem.FocusedPane == pane
		if pane.TabItem != nil {
			if pane.TabItem.FocusedPane != nil && pane.TabItem.FocusedPane != pane {
				pane.TabItem.FocusedPane.SuppressActivityFor(450 * time.Millisecond)
			}
			pane.TabItem.FocusedPane = pane
			tv.UpdatePaneBorders(pane.TabItem)
		}
		pane.clearActivityAlerts()
		if pane.TabItem != nil {
			tv.UpdateTabTitle(pane.TabItem)
		}
		if (!wasFocused || tv.lastActiveSession != curSess) && tv.OnTabChanged != nil {
			tv.lastActiveSession = curSess
			tv.OnTabChanged(curSess)
		}
	})

	term.Widget.Connect("focus-out-event", func() {
		pane.SuppressActivityFor(450 * time.Millisecond)
	})

	lastRows, lastCols := 0, 0
	term.Widget.Connect("size-allocate", func() {
		if pane.Terminal != nil {
			r, c := pane.Terminal.GetRowCount(), pane.Terminal.GetColumnCount()
			if (r != lastRows || c != lastCols) && (lastRows > 0 || lastCols > 0) {
				pane.SuppressActivityFor(450 * time.Millisecond)
			}
			lastRows, lastCols = r, c
		}
	})

	// Linux-style unfocused hover scrolling:
	// If the terminal pane does not have keyboard focus, but the running application
	// requested DECSET 1004 focus tracking (e.g. opencode TUI), wake it up with
	// FocusIn (\033[I) on scroll so it scrolls its chat history without stealing keyboard focus.
	term.Widget.Connect("scroll-event", func(_ *glib.Object, _ *gdk.Event) bool {
		if pane.TabItem != nil && pane.TabItem.FocusedPane != pane {
			if curSess := pane.Session; curSess != nil && curSess.IsFocusTracking() {
				pane.hoverFocusSent = true
				pane.SuppressActivityFor(450 * time.Millisecond)
				pane.Terminal.FeedChild("\x1b[I")
			}
		}
		return false // Let VTE process the scroll event normally
	})

	term.Widget.Connect("leave-notify-event", func(_ *glib.Object, _ *gdk.Event) bool {
		if pane.hoverFocusSent {
			pane.hoverFocusSent = false
			if pane.TabItem != nil && pane.TabItem.FocusedPane != pane {
				if curSess := pane.Session; curSess != nil && curSess.IsFocusTracking() {
					pane.SuppressActivityFor(450 * time.Millisecond)
					pane.Terminal.FeedChild("\x1b[O")
				}
			}
		}
		return false
	})

	return pane
}

// AddTab creates a new tab with custom header
func (tv *TabView) AddTab(sess *session.Session, term *vte.Terminal) (*TabItem, error) {
	contentBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	if err != nil {
		return nil, err
	}
	contentBox.SetHExpand(true)
	contentBox.SetVExpand(true)

	// EventBox wrapper for tab header
	eventBox, _ := gtk.EventBoxNew()
	eventBox.SetEvents(int(gdk.BUTTON_PRESS_MASK | gdk.BUTTON_RELEASE_MASK | gdk.SCROLL_MASK | gdk.SMOOTH_SCROLL_MASK))

	tabBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	tabBox.SetMarginStart(2)
	tabBox.SetMarginEnd(2)


	titleLabel, _ := gtk.LabelNew(sess.Title)
	tabBox.PackStart(titleLabel, true, true, 0)

	closeBtn, _ := gtk.ButtonNewFromIconName("window-close-symbolic", gtk.ICON_SIZE_MENU)
	closeBtn.SetRelief(gtk.RELIEF_NONE)
	closeBtn.SetTooltipText(i18n.T("Закрыть вкладку", "Close tab"))
	tabBox.PackEnd(closeBtn, false, false, 0)

	detachBtn, _ := gtk.ButtonNewFromIconName("window-restore-symbolic", gtk.ICON_SIZE_MENU)
	detachBtn.SetRelief(gtk.RELIEF_NONE)
	detachBtn.SetTooltipText(i18n.T("Открепить вкладку в отдельное окно", "Detach tab to a new window"))
	tabBox.PackEnd(detachBtn, false, false, 0)

	eventBox.Add(tabBox)
	eventBox.ShowAll()

	item := &TabItem{
		ID:         sess.ID,
		Session:    sess,
		Label:      titleLabel,
		TabBox:     tabBox,
		CloseBtn:   closeBtn,
		EventBox:   eventBox,
		ContentBox: contentBox,
		Panes:      make([]*TerminalPane, 0),
	}

	pane := tv.createPane(item, sess, term)
	item.Panes = append(item.Panes, pane)
	item.FocusedPane = pane
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)

	contentBox.PackStart(pane.Box, true, true, 0)
	contentBox.ShowAll()

	plusIdx := -1
	if tv.plusContent != nil && tv.hasPlusTab {
		plusIdx = tv.Notebook.PageNum(tv.plusContent)
	}
	var pageNum int
	if plusIdx >= 0 {
		pageNum = tv.Notebook.InsertPage(contentBox, eventBox, plusIdx)
	} else {
		pageNum = tv.Notebook.AppendPage(contentBox, eventBox)
	}
	tv.Notebook.SetTabReorderable(contentBox, true)
	item.TargetTabIndex = len(tv.items)
	tv.items = append(tv.items, item)

	closeBtn.Connect("clicked", func() {
		tv.CloseTab(item)
	})

	detachBtn.Connect("clicked", func() {
		tv.DetachTab(item)
	})

	eventBox.Connect("scroll-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		return tv.handleTabScroll(event, false)
	})

	eventBox.Connect("button-press-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		btnEvent := gdk.EventButtonNewFromEvent(event)
		if btnEvent.Type() == gdk.EVENT_2BUTTON_PRESS && btnEvent.Button() == gdk.BUTTON_PRIMARY {
			tv.showRenameDialog(item)
			return true
		} else if btnEvent.Button() == gdk.BUTTON_SECONDARY {
			tv.showTabContextMenu(item, btnEvent.Time())
			return true
		} else if btnEvent.Button() == gdk.BUTTON_MIDDLE {
			if !item.IsPinned {
				tv.CloseTab(item)
			}
			return true
		}
		if page := tv.Notebook.PageNum(contentBox); page >= 0 {
			if tv.Notebook.GetCurrentPage() == page {
				glib.IdleAdd(func() {
					target := item.FocusedPane
					if target == nil && len(item.Panes) > 0 {
						target = item.Panes[0]
					}
					if target != nil {
						if target.Terminal != nil {
							target.Terminal.GrabFocus()
						} else if target.Box != nil {
							target.Box.GrabFocus()
						}
					}
				})
			} else {
				tv.Notebook.SetCurrentPage(page)
			}
		}
		return false
	})

	tv.Notebook.SetCurrentPage(pageNum)
	term.GrabFocus()
	return item, nil
}

// AddRDPTab creates a tab embedding a gtk.Socket for RDP
func (tv *TabView) AddRDPTab(sess *session.Session, socket *gtk.Socket) (*TabItem, error) {
	contentBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	if err != nil {
		return nil, err
	}
	contentBox.SetHExpand(true)
	contentBox.SetVExpand(true)

	// EventBox wrapper for tab header
	eventBox, _ := gtk.EventBoxNew()
	eventBox.SetEvents(int(gdk.BUTTON_PRESS_MASK | gdk.BUTTON_RELEASE_MASK | gdk.SCROLL_MASK | gdk.SMOOTH_SCROLL_MASK))

	tabBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	tabBox.SetMarginStart(2)
	tabBox.SetMarginEnd(2)

	titleLabel, _ := gtk.LabelNew(sess.Title)
	tabBox.PackStart(titleLabel, true, true, 0)

	closeBtn, _ := gtk.ButtonNewFromIconName("window-close-symbolic", gtk.ICON_SIZE_MENU)
	closeBtn.SetRelief(gtk.RELIEF_NONE)
	closeBtn.SetTooltipText(i18n.T("Закрыть вкладку", "Close tab"))
	tabBox.PackEnd(closeBtn, false, false, 0)

	detachBtn, _ := gtk.ButtonNewFromIconName("window-restore-symbolic", gtk.ICON_SIZE_MENU)
	detachBtn.SetRelief(gtk.RELIEF_NONE)
	detachBtn.SetTooltipText(i18n.T("Открепить вкладку в отдельное окно", "Detach tab to a new window"))
	tabBox.PackEnd(detachBtn, false, false, 0)

	eventBox.Add(tabBox)
	eventBox.ShowAll()

	item := &TabItem{
		ID:         sess.ID,
		Session:    sess,
		Label:      titleLabel,
		TabBox:     tabBox,
		CloseBtn:   closeBtn,
		EventBox:   eventBox,
		ContentBox: contentBox,
		Panes:      make([]*TerminalPane, 0),
	}

	paneBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	paneBox.SetHExpand(true)
	paneBox.SetVExpand(true)
	if sc, err := paneBox.GetStyleContext(); err == nil && sc != nil {
		sc.AddClass("split-pane")
	}
	if socket != nil {
		paneBox.PackStart(socket, true, true, 0)
	}

	pane := &TerminalPane{
		Session: sess,
		Box:     paneBox,
		TabItem: item,
	}
	item.Panes = append(item.Panes, pane)
	item.FocusedPane = pane
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)
	tv.UpdatePaneBorders(item)

	contentBox.PackStart(pane.Box, true, true, 0)
	contentBox.ShowAll()

	plusIdx := -1
	if tv.plusContent != nil && tv.hasPlusTab {
		plusIdx = tv.Notebook.PageNum(tv.plusContent)
	}
	var pageNum int
	if plusIdx >= 0 {
		pageNum = tv.Notebook.InsertPage(contentBox, eventBox, plusIdx)
	} else {
		pageNum = tv.Notebook.AppendPage(contentBox, eventBox)
	}
	tv.Notebook.SetTabReorderable(contentBox, true)
	item.TargetTabIndex = len(tv.items)
	tv.items = append(tv.items, item)

	closeBtn.Connect("clicked", func() {
		tv.CloseTab(item)
	})

	detachBtn.Connect("clicked", func() {
		tv.DetachTab(item)
	})

	eventBox.Connect("scroll-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		return tv.handleTabScroll(event, false)
	})

	eventBox.Connect("button-press-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		btnEvent := gdk.EventButtonNewFromEvent(event)
		if btnEvent.Type() == gdk.EVENT_2BUTTON_PRESS && btnEvent.Button() == gdk.BUTTON_PRIMARY {
			tv.showRenameDialog(item)
			return true
		} else if btnEvent.Button() == gdk.BUTTON_SECONDARY {
			tv.showTabContextMenu(item, btnEvent.Time())
			return true
		} else if btnEvent.Button() == gdk.BUTTON_MIDDLE {
			if !item.IsPinned {
				tv.CloseTab(item)
			}
			return true
		}
		if page := tv.Notebook.PageNum(contentBox); page >= 0 {
			if tv.Notebook.GetCurrentPage() == page {
				glib.IdleAdd(func() {
					target := item.FocusedPane
					if target == nil && len(item.Panes) > 0 {
						target = item.Panes[0]
					}
					if target != nil {
						if target.Terminal != nil {
							target.Terminal.GrabFocus()
						} else if target.Box != nil {
							target.Box.GrabFocus()
						}
					}
				})
			} else {
				tv.Notebook.SetCurrentPage(page)
			}
		}
		return false
	})

	tv.Notebook.SetCurrentPage(pageNum)
	return item, nil
}

// AddVNCTab creates a tab embedding a gtk.Socket for VNC
func (tv *TabView) AddVNCTab(sess *session.Session, socket *gtk.Socket) (*TabItem, error) {
	contentBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	if err != nil {
		return nil, err
	}
	contentBox.SetHExpand(true)
	contentBox.SetVExpand(true)

	// EventBox wrapper for tab header
	eventBox, _ := gtk.EventBoxNew()
	eventBox.SetEvents(int(gdk.BUTTON_PRESS_MASK | gdk.BUTTON_RELEASE_MASK | gdk.SCROLL_MASK | gdk.SMOOTH_SCROLL_MASK))

	tabBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	tabBox.SetMarginStart(2)
	tabBox.SetMarginEnd(2)

	titleLabel, _ := gtk.LabelNew(sess.Title)
	tabBox.PackStart(titleLabel, true, true, 0)

	closeBtn, _ := gtk.ButtonNewFromIconName("window-close-symbolic", gtk.ICON_SIZE_MENU)
	closeBtn.SetRelief(gtk.RELIEF_NONE)
	closeBtn.SetTooltipText(i18n.T("Закрыть вкладку", "Close tab"))
	tabBox.PackEnd(closeBtn, false, false, 0)

	detachBtn, _ := gtk.ButtonNewFromIconName("window-restore-symbolic", gtk.ICON_SIZE_MENU)
	detachBtn.SetRelief(gtk.RELIEF_NONE)
	detachBtn.SetTooltipText(i18n.T("Открепить вкладку в отдельное окно", "Detach tab to a new window"))
	tabBox.PackEnd(detachBtn, false, false, 0)

	eventBox.Add(tabBox)
	eventBox.ShowAll()

	item := &TabItem{
		ID:         sess.ID,
		Session:    sess,
		Label:      titleLabel,
		TabBox:     tabBox,
		CloseBtn:   closeBtn,
		EventBox:   eventBox,
		ContentBox: contentBox,
		Panes:      make([]*TerminalPane, 0),
	}

	paneBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	paneBox.SetHExpand(true)
	paneBox.SetVExpand(true)
	if sc, err := paneBox.GetStyleContext(); err == nil && sc != nil {
		sc.AddClass("split-pane")
	}
	if socket != nil {
		paneBox.PackStart(socket, true, true, 0)
	}

	pane := &TerminalPane{
		Session: sess,
		Box:     paneBox,
		TabItem: item,
	}
	item.Panes = append(item.Panes, pane)
	item.FocusedPane = pane
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)
	tv.UpdatePaneBorders(item)

	contentBox.PackStart(pane.Box, true, true, 0)
	contentBox.ShowAll()

	plusIdx := -1
	if tv.plusContent != nil && tv.hasPlusTab {
		plusIdx = tv.Notebook.PageNum(tv.plusContent)
	}
	var pageNum int
	if plusIdx >= 0 {
		pageNum = tv.Notebook.InsertPage(contentBox, eventBox, plusIdx)
	} else {
		pageNum = tv.Notebook.AppendPage(contentBox, eventBox)
	}
	tv.Notebook.SetTabReorderable(contentBox, true)
	item.TargetTabIndex = len(tv.items)
	tv.items = append(tv.items, item)

	closeBtn.Connect("clicked", func() {
		tv.CloseTab(item)
	})

	detachBtn.Connect("clicked", func() {
		tv.DetachTab(item)
	})

	eventBox.Connect("scroll-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		return tv.handleTabScroll(event, false)
	})

	eventBox.Connect("button-press-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		btnEvent := gdk.EventButtonNewFromEvent(event)
		if btnEvent.Type() == gdk.EVENT_2BUTTON_PRESS && btnEvent.Button() == gdk.BUTTON_PRIMARY {
			tv.showRenameDialog(item)
			return true
		} else if btnEvent.Button() == gdk.BUTTON_SECONDARY {
			tv.showTabContextMenu(item, btnEvent.Time())
			return true
		} else if btnEvent.Button() == gdk.BUTTON_MIDDLE {
			if !item.IsPinned {
				tv.CloseTab(item)
			}
			return true
		}
		if page := tv.Notebook.PageNum(contentBox); page >= 0 {
			if tv.Notebook.GetCurrentPage() == page {
				glib.IdleAdd(func() {
					target := item.FocusedPane
					if target == nil && len(item.Panes) > 0 {
						target = item.Panes[0]
					}
					if target != nil {
						if target.Terminal != nil {
							target.Terminal.GrabFocus()
						} else if target.Box != nil {
							target.Box.GrabFocus()
						}
					}
				})
			} else {
				tv.Notebook.SetCurrentPage(page)
			}
		}
		return false
	})

	tv.Notebook.SetCurrentPage(pageNum)
	return item, nil
}

// handleTabScroll cycles through open tabs using mouse wheel over tab headers or tab bar
func (tv *TabView) handleTabScroll(event *gdk.Event, checkY bool) bool {
	scrollEvent := gdk.EventScrollNewFromEvent(event)
	// If checkY is true, only handle scrolls within notebook tab strip (top 50px)
	if checkY && scrollEvent.Y() > 50 {
		return false
	}

	nPages := len(tv.items)
	if nPages <= 1 {
		return false
	}

	curr := tv.Notebook.GetCurrentPage()
	if curr >= nPages {
		curr = 0
	}
	var dir int // -1 for previous, +1 for next

	switch scrollEvent.Direction() {
	case gdk.SCROLL_UP, gdk.SCROLL_LEFT:
		dir = -1
	case gdk.SCROLL_DOWN, gdk.SCROLL_RIGHT:
		dir = 1
	case gdk.SCROLL_SMOOTH:
		dy := scrollEvent.DeltaY()
		dx := scrollEvent.DeltaX()
		if dy < -0.01 || dx < -0.01 {
			dir = -1
		} else if dy > 0.01 || dx > 0.01 {
			dir = 1
		}
	}

	if dir == 0 {
		return false
	}

	nextPage := curr + dir
	if nextPage < 0 {
		nextPage = nPages - 1
	} else if nextPage >= nPages {
		nextPage = 0
	}

	tv.Notebook.SetCurrentPage(nextPage)
	return true
}

// FindPaneBySessionID finds a pane in the tab item matching the given session ID
func (tv *TabView) FindPaneBySessionID(item *TabItem, sessionID string) *TerminalPane {
	if item == nil || sessionID == "" {
		return nil
	}
	for _, p := range item.Panes {
		if p.Session != nil && p.Session.ID == sessionID {
			return p
		}
	}
	return nil
}

// SplitActiveTab splits the focused pane in the tab (vertical = left/right, horizontal = top/bottom)
func (tv *TabView) SplitActiveTab(item *TabItem, newSess *session.Session, newTerm *vte.Terminal, vertical bool) error {
	return tv.SplitPane(item, nil, newSess, newTerm, vertical)
}

// SplitPane splits the specified targetPane (or focused pane if nil) in the tab (vertical = left/right, horizontal = top/bottom)
func (tv *TabView) SplitPane(item *TabItem, targetPane *TerminalPane, newSess *session.Session, newTerm *vte.Terminal, vertical bool) error {
	if item == nil || item.ContentBox == nil {
		log.Printf("[TAB] SplitPane: item or ContentBox is nil")
		return nil
	}

	if targetPane == nil {
		targetPane = item.FocusedPane
	}
	if targetPane == nil && len(item.Panes) > 0 {
		targetPane = item.Panes[0]
	}
	if targetPane == nil {
		log.Printf("[TAB] SplitPane: no target pane available")
		return nil
	}

	log.Printf("[TAB] Splitting pane %q (vertical=%v)", targetPane.Session.Title, vertical)

	// Orientation: vertical = left/right (ORIENTATION_HORIZONTAL), horizontal = top/bottom (ORIENTATION_VERTICAL)
	orientation := gtk.ORIENTATION_VERTICAL
	if vertical {
		orientation = gtk.ORIENTATION_HORIZONTAL
	}

	paned, err := gtk.PanedNew(orientation)
	if err != nil {
		return err
	}
	paned.SetWideHandle(true)
	paned.SetHExpand(true)
	paned.SetVExpand(true)

	newPane := tv.createPane(item, newSess, newTerm)
	if vertical {
		newPane.SplitDirection = "vertical"
	} else {
		newPane.SplitDirection = "horizontal"
	}
	if targetPane != nil && targetPane.Session != nil {
		newPane.ParentSessionID = targetPane.Session.ID
	}

	// Determine parent container of targetPane.Box
	parentObj, pErr := targetPane.Box.GetParent()
	if pErr != nil || parentObj == nil {
		log.Printf("[TAB] ERROR: cannot get parent of target pane: %v", pErr)
		return pErr
	}

	if areWidgetsEqual(parentObj, item.ContentBox) {
		// Target pane was directly in contentBox
		item.ContentBox.Remove(targetPane.Box)
		paned.Pack1(targetPane.Box, true, false)
		paned.Pack2(newPane.Box, true, false)
		item.ContentBox.PackStart(paned, true, true, 0)
	} else {
		// Target pane was inside an existing Paned
		parentPaned := toPaned(parentObj)
		c1, _ := parentPaned.GetChild1()

		if c1 != nil && areWidgetsEqual(c1, targetPane.Box) {
			parentPaned.Remove(targetPane.Box)
			paned.Pack1(targetPane.Box, true, false)
			paned.Pack2(newPane.Box, true, false)
			parentPaned.Pack1(paned, true, false)
		} else {
			parentPaned.Remove(targetPane.Box)
			paned.Pack1(targetPane.Box, true, false)
			paned.Pack2(newPane.Box, true, false)
			parentPaned.Pack2(paned, true, false)
		}
	}

	// Auto-center divider at 50%
	paned.Connect("size-allocate", func() {
		if vertical {
			w := paned.GetAllocatedWidth()
			if w > 40 && paned.GetPosition() <= 10 {
				paned.SetPosition(w / 2)
			}
		} else {
			h := paned.GetAllocatedHeight()
			if h > 40 && paned.GetPosition() <= 10 {
				paned.SetPosition(h / 2)
			}
		}
	})

	item.Panes = append(item.Panes, newPane)
	item.FocusedPane = newPane
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)

	item.ContentBox.ShowAll()
	newTerm.GrabFocus()
	return nil
}

// ClosePane removes an individual split pane from the tab hierarchy
func (tv *TabView) ClosePane(pane *TerminalPane) {
	if pane == nil || pane.TabItem == nil {
		return
	}
	item := pane.TabItem
	if len(item.Panes) <= 1 {
		tv.CloseTab(item)
		return
	}
	pane.cancelPendingActivity()

	parentObj, pErr := pane.Box.GetParent()
	if pErr != nil || parentObj == nil {
		return
	}

	parentPaned := toPaned(parentObj)
	c1, _ := parentPaned.GetChild1()
	c2, _ := parentPaned.GetChild2()

	var sibling gtk.IWidget
	if c1 != nil && areWidgetsEqual(c1, pane.Box) {
		sibling = c2
	} else {
		sibling = c1
	}

	grandParentObj, _ := parentPaned.GetParent()
	parentPaned.Remove(pane.Box)
	if sibling != nil {
		parentPaned.Remove(sibling)
	}

	if grandParentObj != nil {
		if areWidgetsEqual(grandParentObj, item.ContentBox) {
			item.ContentBox.Remove(parentPaned)
			if sibling != nil {
				item.ContentBox.PackStart(sibling, true, true, 0)
			}
		} else {
			grandPaned := toPaned(grandParentObj)
			gc1, _ := grandPaned.GetChild1()
			if gc1 != nil && areWidgetsEqual(gc1, parentPaned) {
				grandPaned.Remove(parentPaned)
				if sibling != nil {
					grandPaned.Pack1(sibling, true, false)
				}
			} else {
				grandPaned.Remove(parentPaned)
				if sibling != nil {
					grandPaned.Pack2(sibling, true, false)
				}
			}
		}
	}

	// Remove from item.Panes
	newPanes := make([]*TerminalPane, 0, len(item.Panes)-1)
	for _, p := range item.Panes {
		if p != pane {
			newPanes = append(newPanes, p)
		}
	}
	item.Panes = newPanes
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)

	if pane.Session != nil {
		s := pane.Session
		go func() {
			_ = s.Close()
		}()
	}
	if pane.Terminal != nil {
		pane.Terminal.Destroy()
	}
	if pane.Box != nil {
		pane.Box.Destroy()
	}

	if len(item.Panes) > 0 {
		item.FocusedPane = item.Panes[0]
		if item.FocusedPane.Terminal != nil {
			item.FocusedPane.Terminal.GrabFocus()
		}
	}

	item.ContentBox.ShowAll()
}

// AddTabWithPane creates a new TabItem using an existing TerminalPane (used for unsplitting / detaching)
func (tv *TabView) AddTabWithPane(pane *TerminalPane) (*TabItem, error) {
	if pane == nil || pane.Session == nil {
		return nil, fmt.Errorf("invalid pane")
	}

	contentBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	if err != nil {
		return nil, err
	}
	contentBox.SetHExpand(true)
	contentBox.SetVExpand(true)

	eventBox, _ := gtk.EventBoxNew()
	eventBox.SetEvents(int(gdk.BUTTON_PRESS_MASK | gdk.BUTTON_RELEASE_MASK | gdk.SCROLL_MASK | gdk.SMOOTH_SCROLL_MASK))

	tabBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	tabBox.SetMarginStart(2)
	tabBox.SetMarginEnd(2)


	titleLabel, _ := gtk.LabelNew(pane.Session.Title)
	tabBox.PackStart(titleLabel, true, true, 0)

	closeBtn, _ := gtk.ButtonNewFromIconName("window-close-symbolic", gtk.ICON_SIZE_MENU)
	closeBtn.SetRelief(gtk.RELIEF_NONE)
	closeBtn.SetTooltipText(i18n.T("Закрыть вкладку", "Close tab"))
	tabBox.PackEnd(closeBtn, false, false, 0)

	detachBtn, _ := gtk.ButtonNewFromIconName("window-restore-symbolic", gtk.ICON_SIZE_MENU)
	detachBtn.SetRelief(gtk.RELIEF_NONE)
	detachBtn.SetTooltipText(i18n.T("Открепить вкладку в отдельное окно", "Detach tab to a new window"))
	tabBox.PackEnd(detachBtn, false, false, 0)

	eventBox.Add(tabBox)
	eventBox.ShowAll()

	item := &TabItem{
		ID:          pane.Session.ID,
		Session:     pane.Session,
		Label:       titleLabel,
		TabBox:      tabBox,
		EventBox:    eventBox,
		ContentBox:  contentBox,
		Panes:       []*TerminalPane{pane},
		FocusedPane: pane,
	}

	pane.TabItem = item
	pane.SplitDirection = ""
	pane.ParentSessionID = ""
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)

	// Ensure pane.Box has no lingering parent before packing
	removeWidgetFromParent(pane.Box)

	contentBox.PackStart(pane.Box, true, true, 0)
	contentBox.ShowAll()

	plusIdx := -1
	if tv.plusContent != nil && tv.hasPlusTab {
		plusIdx = tv.Notebook.PageNum(tv.plusContent)
	}
	var pageNum int
	if plusIdx >= 0 {
		pageNum = tv.Notebook.InsertPage(contentBox, eventBox, plusIdx)
	} else {
		pageNum = tv.Notebook.AppendPage(contentBox, eventBox)
	}
	tv.Notebook.SetTabReorderable(contentBox, true)
	item.TargetTabIndex = len(tv.items)
	tv.items = append(tv.items, item)

	closeBtn.Connect("clicked", func() {
		tv.CloseTab(item)
	})

	detachBtn.Connect("clicked", func() {
		tv.DetachTab(item)
	})

	eventBox.Connect("scroll-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		return tv.handleTabScroll(event, false)
	})

	eventBox.Connect("button-press-event", func(_ *gtk.EventBox, event *gdk.Event) bool {
		btnEvent := gdk.EventButtonNewFromEvent(event)
		if btnEvent.Type() == gdk.EVENT_2BUTTON_PRESS && btnEvent.Button() == gdk.BUTTON_PRIMARY {
			tv.showRenameDialog(item)
			return true
		} else if btnEvent.Button() == gdk.BUTTON_SECONDARY {
			tv.showTabContextMenu(item, btnEvent.Time())
			return true
		} else if btnEvent.Button() == gdk.BUTTON_MIDDLE {
			if !item.IsPinned {
				tv.CloseTab(item)
			}
			return true
		}
		if page := tv.Notebook.PageNum(contentBox); page >= 0 {
			if tv.Notebook.GetCurrentPage() == page {
				glib.IdleAdd(func() {
					target := item.FocusedPane
					if target == nil && len(item.Panes) > 0 {
						target = item.Panes[0]
					}
					if target != nil {
						if target.Terminal != nil {
							target.Terminal.GrabFocus()
						} else if target.Box != nil {
							target.Box.GrabFocus()
						}
					}
				})
			} else {
				tv.Notebook.SetCurrentPage(page)
			}
		}
		return false
	})

	tv.Notebook.SetCurrentPage(pageNum)
	if pane.Terminal != nil {
		pane.Terminal.GrabFocus()
	}
	return item, nil
}

// UnsplitTab detaches the currently active/focused split pane into its own individual tab
func (tv *TabView) UnsplitTab(item *TabItem) {
	if item == nil || len(item.Panes) <= 1 {
		log.Printf("[TAB] UnsplitTab: item is nil or has <= 1 panes")
		return
	}

	pane := item.FocusedPane
	if pane == nil {
		pane = item.Panes[len(item.Panes)-1]
	}

	log.Printf("[TAB] Detaching active pane %q from tab %q (remaining panes: %d)", pane.Session.Title, item.Session.Title, len(item.Panes)-1)

	parentObj, pErr := pane.Box.GetParent()
	if pErr != nil || parentObj == nil {
		log.Printf("[TAB] ERROR: cannot get parent of pane.Box: %v", pErr)
		return
	}

	parentPaned := toPaned(parentObj)
	c1, _ := parentPaned.GetChild1()
	c2, _ := parentPaned.GetChild2()

	var sibling gtk.IWidget
	if c1 != nil && areWidgetsEqual(c1, pane.Box) {
		sibling = c2
	} else {
		sibling = c1
	}

	grandParentObj, _ := parentPaned.GetParent()
	parentPaned.Remove(pane.Box)
	if sibling != nil {
		parentPaned.Remove(sibling)
	}

	if grandParentObj != nil {
		if areWidgetsEqual(grandParentObj, item.ContentBox) {
			item.ContentBox.Remove(parentPaned)
			if sibling != nil {
				item.ContentBox.PackStart(sibling, true, true, 0)
			}
		} else {
			grandPaned := toPaned(grandParentObj)
			gc1, _ := grandPaned.GetChild1()
			if gc1 != nil && areWidgetsEqual(gc1, parentPaned) {
				grandPaned.Remove(parentPaned)
				if sibling != nil {
					grandPaned.Pack1(sibling, true, false)
				}
			} else {
				grandPaned.Remove(parentPaned)
				if sibling != nil {
					grandPaned.Pack2(sibling, true, false)
				}
			}
		}
	}

	// Remove detached pane from item.Panes
	newPanes := make([]*TerminalPane, 0, len(item.Panes)-1)
	for _, p := range item.Panes {
		if p != pane {
			newPanes = append(newPanes, p)
		}
	}
	item.Panes = newPanes

	// If only 1 pane left in original tab, clear split markers
	if len(item.Panes) == 1 {
		item.Panes[0].SplitDirection = ""
		item.Panes[0].ParentSessionID = ""
	}

	// Update focus and session of original tab
	if len(item.Panes) > 0 {
		item.FocusedPane = item.Panes[0]
		if item.Session == pane.Session {
			item.Session = item.Panes[0].Session
			item.ID = item.Session.ID
		}
		tv.UpdateTabTitle(item)
		tv.UpdatePaneBorders(item)
	}

	item.ContentBox.ShowAll()

	// Open detached pane as its own new tab
	newTab, err := tv.AddTabWithPane(pane)
	if err != nil {
		log.Printf("[TAB] ERROR adding tab for detached pane %q: %v", pane.Session.Title, err)
		return
	}

	pageNum := tv.Notebook.PageNum(newTab.ContentBox)
	if pageNum >= 0 {
		tv.Notebook.SetCurrentPage(pageNum)
	}
	if pane.Terminal != nil {
		pane.Terminal.GrabFocus()
	}

	log.Printf("[TAB] Pane %q detached into new tab successfully. Original tab %q now has %d pane(s).", pane.Session.Title, item.Session.Title, len(item.Panes))
}

// DetachTab detaches an entire tab into its own independent window
func (tv *TabView) DetachTab(item *TabItem) {
	if item == nil {
		return
	}
	if item.DetachedWindow != nil {
		item.DetachedWindow.Present()
		return
	}

	pageNum := tv.Notebook.PageNum(item.ContentBox)
	if pageNum < 0 {
		return
	}

	item.ContentBox.Ref()
	tv.Notebook.RemovePage(pageNum)

	win, err := gtk.WindowNew(gtk.WINDOW_TOPLEVEL)
	if err != nil {
		item.ContentBox.Unref()
		return
	}
	win.SetTitle(tv.GetTabTitle(item) + " — PAC NextGen")
	win.SetDefaultSize(1000, 650)
	win.SetPosition(gtk.WIN_POS_CENTER)

	// Top control bar
	topBar, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 6)
	topBar.SetMarginStart(6)
	topBar.SetMarginEnd(6)
	topBar.SetMarginTop(4)
	topBar.SetMarginBottom(4)

	btnRedock, _ := gtk.ButtonNewWithLabel(i18n.T("📌 Прикрепить обратно", "📌 Re-dock to main window"))
	btnRedock.SetTooltipText(i18n.T("Вернуть вкладку в главное окно PAC", "Return tab to main PAC window"))
	btnRedock.Connect("clicked", func() {
		tv.RedockTab(item)
	})
	topBar.PackStart(btnRedock, false, false, 0)

	titleLbl, _ := gtk.LabelNew("")
	titleLbl.SetMarkup(fmt.Sprintf("<b>%s</b>", tv.GetTabTitle(item)))
	titleLbl.SetHExpand(true)
	titleLbl.SetXAlign(0.5)
	topBar.PackStart(titleLbl, true, true, 0)

	winBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	winBox.PackStart(topBar, false, false, 0)
	winBox.PackStart(item.ContentBox, true, true, 0)
	item.ContentBox.Unref()

	win.Add(winBox)
	item.DetachedWindow = win
	item.DetachedWinBox = winBox

	win.Connect("delete-event", func() bool {
		tv.CloseTab(item)
		return false
	})

	win.ShowAll()
	win.Present()

	if item.FocusedPane != nil && item.FocusedPane.Terminal != nil {
		item.FocusedPane.Terminal.GrabFocus()
	}
}

// RedockTab returns a detached window back into the main notebook
func (tv *TabView) RedockTab(item *TabItem) {
	if item == nil || item.DetachedWindow == nil || item.DetachedWinBox == nil {
		return
	}

	win := item.DetachedWindow
	winBox := item.DetachedWinBox
	item.DetachedWindow = nil
	item.DetachedWinBox = nil

	item.ContentBox.Ref()
	winBox.Remove(item.ContentBox)

	plusIdx := -1
	if tv.plusContent != nil && tv.hasPlusTab {
		plusIdx = tv.Notebook.PageNum(tv.plusContent)
	}
	var pageNum int
	if plusIdx >= 0 {
		pageNum = tv.Notebook.InsertPage(item.ContentBox, item.EventBox, plusIdx)
	} else {
		pageNum = tv.Notebook.AppendPage(item.ContentBox, item.EventBox)
	}
	item.ContentBox.Unref()

	tv.Notebook.SetTabReorderable(item.ContentBox, true)
	if pageNum >= 0 {
		tv.Notebook.SetCurrentPage(pageNum)
	}

	win.Destroy()

	if item.FocusedPane != nil && item.FocusedPane.Terminal != nil {
		item.FocusedPane.Terminal.GrabFocus()
	}
}

// CloseTab closes entire tab and all underlying split sessions
func (tv *TabView) CloseTab(item *TabItem) {
	if item == nil {
		return
	}

	if item.DetachedWindow != nil {
		item.DetachedWindow.Destroy()
		item.DetachedWindow = nil
		item.DetachedWinBox = nil
	}

	tv.isClosingTab = true
	defer func() {
		tv.isClosingTab = false
	}()

	// Remove from tv.items FIRST so len(tv.items) and GetCurrentTab reflect new state immediately
	newItems := make([]*TabItem, 0, len(tv.items)-1)
	for _, it := range tv.items {
		if it != item {
			newItems = append(newItems, it)
		}
	}
	tv.items = newItems

	// Close all pane sessions
	for _, p := range item.Panes {
		p.cancelPendingActivity()
		if p.Session != nil {
			s := p.Session
			if tv.OnTabClosed != nil {
				tv.OnTabClosed(s)
			}
			go func() {
				_ = s.Close()
			}()
		}
		if p.Terminal != nil {
			p.Terminal.Destroy()
		}
		if p.Box != nil {
			p.Box.Destroy()
		}
	}

	pageNum := tv.Notebook.PageNum(item.ContentBox)
	if pageNum >= 0 {
		tv.Notebook.RemovePage(pageNum)
	}

	if len(tv.items) == 0 {
		tv.lastActiveSession = nil
		if tv.OnTabChanged != nil {
			tv.OnTabChanged(nil)
		}
	} else {
		cur := tv.GetCurrentTab()
		if cur != nil && cur.FocusedPane != nil && cur.FocusedPane.Session != nil {
			tv.lastActiveSession = cur.FocusedPane.Session
			if tv.OnTabChanged != nil {
				tv.OnTabChanged(cur.FocusedPane.Session)
			}
		}
	}
}

// CloseOtherTabs closes all non-pinned tabs except the specified one
func (tv *TabView) CloseOtherTabs(keepItem *TabItem) {
	for _, it := range append([]*TabItem(nil), tv.items...) {
		if it != keepItem && !it.IsPinned {
			tv.CloseTab(it)
		}
	}
}

// CloseTabsToRight closes all non-pinned tabs to the right of the specified one
func (tv *TabView) CloseTabsToRight(fromItem *TabItem) {
	idx := -1
	for i, it := range tv.items {
		if it == fromItem {
			idx = i
			break
		}
	}
	if idx >= 0 && idx < len(tv.items)-1 {
		for i := len(tv.items) - 1; i > idx; i-- {
			if !tv.items[i].IsPinned {
				tv.CloseTab(tv.items[i])
			}
		}
	}
}

// CloseAllTabs closes all non-pinned open tabs
func (tv *TabView) CloseAllTabs() {
	for _, it := range append([]*TabItem(nil), tv.items...) {
		if !it.IsPinned {
			tv.CloseTab(it)
		}
	}
}

// GetCurrentTab returns active selected TabItem
func (tv *TabView) GetCurrentTab() *TabItem {
	pageNum := tv.Notebook.GetCurrentPage()
	if pageNum < 0 {
		return nil
	}
	widget, err := tv.Notebook.GetNthPage(pageNum)
	if err != nil || widget == nil {
		return nil
	}
	for _, item := range tv.items {
		if areWidgetsEqual(item.ContentBox, widget) {
			return item
		}
	}
	return nil
}

// FindPaneBySession finds the TerminalPane containing the given session
func (tv *TabView) FindPaneBySession(sess *session.Session) *TerminalPane {
	if sess == nil {
		return nil
	}
	for _, item := range tv.items {
		for _, p := range item.Panes {
			if p.Session == sess || (p.Session != nil && p.Session.ID == sess.ID) {
				return p
			}
		}
	}
	return nil
}

// FindTabBySession finds TabItem by Session ID or session instance
func (tv *TabView) FindTabBySession(sess *session.Session) *TabItem {
	if sess == nil {
		return nil
	}
	for _, item := range tv.items {
		for _, p := range item.Panes {
			if p.Session == sess || p.Session.ID == sess.ID {
				return item
			}
		}
		if item.Session == sess || item.Session.ID == sess.ID {
			return item
		}
	}
	return nil
}

// SelectSession switches notebook to the tab containing session with specified ID
func (tv *TabView) SelectSession(sessID string) {
	for idx, item := range tv.items {
		if item.Session != nil && item.Session.ID == sessID {
			tv.Notebook.SetCurrentPage(idx)
			return
		}
		for _, p := range item.Panes {
			if p.Session != nil && p.Session.ID == sessID {
				tv.Notebook.SetCurrentPage(idx)
				return
			}
		}
	}
}

func (tv *TabView) showRenameDialog(item *TabItem) {
	dlg, _ := gtk.DialogNew()
	dlg.SetTitle(i18n.T("Переименовать", "Rename"))
	dlg.SetModal(true)
	dlg.SetDefaultSize(300, 100)

	contentArea, _ := dlg.GetContentArea()
	entry, _ := gtk.EntryNew()
	entry.SetText(tv.GetTabTitle(item))
	entry.SetActivatesDefault(true)
	contentArea.Add(entry)

	_, _ = dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	btnOk, _ := dlg.AddButton(i18n.T("Сохранить", "Save"), gtk.RESPONSE_OK)
	btnOk.SetCanDefault(true)
	dlg.SetDefault(btnOk)

	dlg.ShowAll()

	if dlg.Run() == gtk.RESPONSE_OK {
		newTitle, _ := entry.GetText()
		if newTitle != "" {
			item.Session.Title = newTitle
			if len(item.Panes) > 0 && item.FocusedPane != nil && item.FocusedPane.Session != nil {
				item.FocusedPane.Session.Title = newTitle
			}
			tv.UpdateTabTitle(item)
			tv.UpdatePaneBorders(item)
		}
	}
	dlg.Destroy()
}

func (tv *TabView) showTabContextMenu(item *TabItem, eventTime uint32) {
	menu, _ := gtk.MenuNew()

	// 1. Goto TAB ▸
	mGoto, _ := gtk.MenuItemNewWithLabel(i18n.T("Перейти к вкладке", "Goto TAB"))
	gotoSubmenu, _ := gtk.MenuNew()
	for idx, it := range tv.items {
		tabIdx := idx
		mTab, _ := gtk.MenuItemNewWithLabel(fmt.Sprintf("%d: %s", tabIdx+1, tv.GetTabTitle(it)))
		mTab.Connect("activate", func() {
			tv.Notebook.SetCurrentPage(tabIdx)
		})
		gotoSubmenu.Append(mTab)
	}
	mGoto.SetSubmenu(gotoSubmenu)
	menu.Append(mGoto)

	// 2. Pin / Unpin TAB
	pinLabel := i18n.T("📌 Закрепить вкладку", "📌 Pin Tab")
	if item != nil && item.IsPinned {
		pinLabel = i18n.T("Открепить вкладку (Unpin)", "Unpin Tab")
	}
	mPin, _ := gtk.MenuItemNewWithLabel(pinLabel)
	mPin.Connect("activate", func() {
		tv.TogglePinTab(item)
	})
	menu.Append(mPin)

	// 2a. Activity Monitor mode submenu
	menu.Append(tv.buildActivityMonitorSubmenu(item))

	// 2b. Open Browser via Tunnel (for SSH sessions)
	if item != nil && item.Session != nil && item.Session.Host != nil && item.Session.Host.Protocol == storage.ProtoSSH {
		h := item.Session.Host
		mBrowser, _ := gtk.MenuItemNewWithLabel(i18n.T("🌐 Открыть браузер через туннель...", "🌐 Open Browser via Tunnel..."))
		mBrowser.Connect("activate", func() {
			if tv.OnOpenBrowserTunnel != nil {
				tv.OnOpenBrowserTunnel(h)
			}
		})
		menu.Append(mBrowser)
	}

	// 2c. Detach TAB to a new Window
	mDetach, _ := gtk.MenuItemNewWithLabel(i18n.T("Открепить вкладку в новое окно", "Detach TAB to a new Window"))
	mDetach.SetSensitive(item != nil && item.DetachedWindow == nil)
	mDetach.Connect("activate", func() {
		tv.DetachTab(item)
	})
	menu.Append(mDetach)

	// 3. Split ▸
	mSplit, _ := gtk.MenuItemNewWithLabel(i18n.T("Разделить", "Split"))
	splitSubmenu, _ := gtk.MenuNew()

	mSplitV, _ := gtk.MenuItemNewWithLabel(i18n.T("По вертикали", "Vertically"))
	mSplitV.SetSubmenu(tv.buildSplitSubmenu(item, item.Session, true))
	splitSubmenu.Append(mSplitV)

	mSplitH, _ := gtk.MenuItemNewWithLabel(i18n.T("По горизонтали", "Horizontally"))
	mSplitH.SetSubmenu(tv.buildSplitSubmenu(item, item.Session, false))
	splitSubmenu.Append(mSplitH)

	if len(item.Panes) > 1 {
		mUnsplit, _ := gtk.MenuItemNewWithLabel(i18n.T("Разгруппировать (↔)", "Unsplit (↔)"))
		mUnsplit.Connect("activate", func() {
			tv.UnsplitTab(item)
		})
		splitSubmenu.Append(mUnsplit)
	}

	mSplit.SetSubmenu(splitSubmenu)
	menu.Append(mSplit)

	// 4. Cluster ▸
	mCluster, _ := gtk.MenuItemNewWithLabel(i18n.T("Кластер", "Cluster"))
	clusterSubmenu, _ := gtk.MenuNew()

	mAddCluster, _ := gtk.MenuItemNewWithLabel(i18n.T("Добавить в кластер", "Add to cluster"))
	mAddCluster.Connect("activate", func() {
		if tv.OnClusterAdmin != nil {
			tv.OnClusterAdmin()
		}
	})
	clusterSubmenu.Append(mAddCluster)

	mRemCluster, _ := gtk.MenuItemNewWithLabel(i18n.T("Удалить из кластера", "Remove from cluster"))
	mRemCluster.SetSensitive(false)
	clusterSubmenu.Append(mRemCluster)

	mClusterAdmin, _ := gtk.MenuItemNewWithLabel(i18n.T("Управление кластерами...", "Cluster admin..."))
	mClusterAdmin.Connect("activate", func() {
		if tv.OnClusterAdmin != nil {
			tv.OnClusterAdmin()
		}
	})
	clusterSubmenu.Append(mClusterAdmin)

	mCluster.SetSubmenu(clusterSubmenu)
	menu.Append(mCluster)

	// 7. Find...
	mFind, _ := gtk.MenuItemNewWithLabel(i18n.T("Поиск...", "Find..."))
	mFind.Connect("activate", func() {
		if tv.OnFindRequested != nil {
			tv.OnFindRequested(item)
		}
	})
	menu.Append(mFind)

	// 8. Save session log...
	mSaveLog, _ := gtk.MenuItemNewWithLabel(i18n.T("Сохранить журнал сессии...", "Save session log..."))
	mSaveLog.Connect("activate", func() {
		if tv.OnSaveLogRequested != nil {
			tv.OnSaveLogRequested(item.Session)
		}
	})
	menu.Append(mSaveLog)

	// 8b. Record session (asciinema .cast)
	recSess := item.Session
	if item.FocusedPane != nil && item.FocusedPane.Session != nil {
		recSess = item.FocusedPane.Session
	}
	if recSess != nil {
		recLabel := i18n.T("⏺ Начать запись сессии (asciinema .cast)", "⏺ Start session recording (asciinema .cast)")
		if recSess.IsRecording() {
			recLabel = i18n.T("⏹ Остановить запись (asciinema .cast)", "⏹ Stop recording (asciinema .cast)")
		}
		mRec, _ := gtk.MenuItemNewWithLabel(recLabel)
		mRec.Connect("activate", func() {
			if tv.OnToggleRecordingRequested != nil {
				tv.OnToggleRecordingRequested(recSess)
			}
		})
		menu.Append(mRec)
	}

	// 9. Edit session...
	mEditSession, _ := gtk.MenuItemNewWithLabel(i18n.T("Редактировать сессию...", "Edit session..."))
	mEditSession.Connect("activate", func() {
		if tv.OnEditHostRequested != nil && item.Session != nil && item.Session.Host != nil {
			tv.OnEditHostRequested(item.Session.Host)
		}
	})
	menu.Append(mEditSession)

	// 10. Temporary TAB Label change...
	mRename, _ := gtk.MenuItemNewWithLabel(i18n.T("Переименовать...", "Rename..."))
	mRename.Connect("activate", func() {
		tv.showRenameDialog(item)
	})
	menu.Append(mRename)

	// 11. New connection
	mNewConn, _ := gtk.MenuItemNewWithLabel(i18n.T("Новое...", "New..."))
	mNewConn.Connect("activate", func() {
		if tv.OnNewConnection != nil {
			tv.OnNewConnection()
		}
	})
	menu.Append(mNewConn)

	// 12. Duplicate connection
	mDuplicate, _ := gtk.MenuItemNewWithLabel(i18n.T("Дублировать", "Duplicate"))
	mDuplicate.Connect("activate", func() {
		if tv.OnDuplicateRequested != nil {
			tv.OnDuplicateRequested(item.Session)
		}
	})
	menu.Append(mDuplicate)

	// 13. Disconnect session
	mDisconnect, _ := gtk.MenuItemNewWithLabel(i18n.T("Отключить сессию", "Disconnect session"))
	mDisconnect.Connect("activate", func() {
		targetSess := item.Session
		var targetTerm *vte.Terminal
		if item.FocusedPane != nil {
			if item.FocusedPane.Session != nil {
				targetSess = item.FocusedPane.Session
			}
			targetTerm = item.FocusedPane.Terminal
		} else if len(item.Panes) > 0 {
			targetTerm = item.Panes[0].Terminal
		}
		if targetSess != nil {
			if tv.OnDisconnectRequested != nil && targetTerm != nil {
				tv.OnDisconnectRequested(targetSess, targetTerm)
			} else {
				s := targetSess
				go func() {
					_ = s.Close()
				}()
			}
		}
	})
	menu.Append(mDisconnect)

	// 14. Restart session
	mRestart, _ := gtk.MenuItemNewWithLabel(i18n.T("Перезапустить сессию", "Restart session"))
	mRestart.Connect("activate", func() {
		if tv.OnReconnectRequested != nil {
			tv.OnReconnectRequested(item.Session)
		}
	})
	menu.Append(mRestart)

	// 15. Close terminal
	mClose, _ := gtk.MenuItemNewWithLabel(i18n.T("Закрыть терминал", "Close terminal"))
	mClose.Connect("activate", func() {
		tv.CloseTab(item)
	})
	menu.Append(mClose)

	// 16. Close other terminals
	mCloseOthers, _ := gtk.MenuItemNewWithLabel(i18n.T("Закрыть другие терминалы", "Close other terminals"))
	mCloseOthers.Connect("activate", func() {
		tv.CloseOtherTabs(item)
	})
	if len(tv.items) <= 1 {
		mCloseOthers.SetSensitive(false)
	}
	menu.Append(mCloseOthers)

	// 17. Close all terminals
	mCloseAll, _ := gtk.MenuItemNewWithLabel(i18n.T("Закрыть все терминалы", "Close all terminals"))
	mCloseAll.Connect("activate", func() {
		tv.CloseAllTabs()
	})
	menu.Append(mCloseAll)

	menu.ShowAll()
	menu.PopupAtPointer(nil)
}

func (tv *TabView) showTerminalContextMenu(pane *TerminalPane, eventTime uint32) {
	menu, _ := gtk.MenuNew()

	mCopy, _ := gtk.MenuItemNewWithLabel(i18n.T("Копировать", "Copy"))
	mCopy.Connect("activate", func() {
		pane.Terminal.CopyClipboard()
	})
	menu.Append(mCopy)

	mPaste, _ := gtk.MenuItemNewWithLabel(i18n.T("Вставить", "Paste"))
	mPaste.Connect("activate", func() {
		pane.Terminal.PasteClipboard()
	})
	menu.Append(mPaste)

	mReset, _ := gtk.MenuItemNewWithLabel(i18n.T("Сбросить терминал (Reset)", "Reset terminal"))
	mReset.Connect("activate", func() {
		pane.Terminal.ResetTerminal()
	})
	menu.Append(mReset)

	sep1, _ := gtk.SeparatorMenuItemNew()
	menu.Append(sep1)

	mSplitH, _ := gtk.MenuItemNewWithLabel(i18n.T("Разделить по горизонтали (сверху / снизу)", "Split horizontally (top / bottom)"))
	mSplitH.SetSubmenu(tv.buildSplitSubmenu(pane.TabItem, pane.Session, false))
	menu.Append(mSplitH)

	mSplitV, _ := gtk.MenuItemNewWithLabel(i18n.T("Разделить по вертикали (слева / справа)", "Split vertically (left / right)"))
	mSplitV.SetSubmenu(tv.buildSplitSubmenu(pane.TabItem, pane.Session, true))
	menu.Append(mSplitV)

	if len(pane.TabItem.Panes) > 1 {
		mDetach, _ := gtk.MenuItemNewWithLabel(i18n.T("Разгруппировать: вынести в новую вкладку (↔)", "Detach to new tab (↔)"))
		mDetach.Connect("activate", func() {
			pane.TabItem.FocusedPane = pane
			tv.UnsplitTab(pane.TabItem)
		})
		menu.Append(mDetach)

		mClosePane, _ := gtk.MenuItemNewWithLabel(i18n.T("Закрыть этот терминал", "Close this terminal"))
		mClosePane.Connect("activate", func() {
			tv.ClosePane(pane)
		})
		menu.Append(mClosePane)
	}

	sep2, _ := gtk.SeparatorMenuItemNew()
	menu.Append(sep2)

	mFind, _ := gtk.MenuItemNewWithLabel(i18n.T("Поиск в терминале...", "Find in terminal..."))
	mFind.Connect("activate", func() {
		pane.Search.Show()
	})
	menu.Append(mFind)

	if pane.Session != nil {
		recSess := pane.Session
		recLabel := i18n.T("⏺ Начать запись сессии (asciinema .cast)", "⏺ Start session recording (asciinema .cast)")
		if recSess.IsRecording() {
			recLabel = i18n.T("⏹ Остановить запись (asciinema .cast)", "⏹ Stop recording (asciinema .cast)")
		}
		mRec, _ := gtk.MenuItemNewWithLabel(recLabel)
		mRec.Connect("activate", func() {
			if tv.OnToggleRecordingRequested != nil {
				tv.OnToggleRecordingRequested(recSess)
			}
		})
		menu.Append(mRec)
	}

	mClear, _ := gtk.MenuItemNewWithLabel(i18n.T("Очистить терминал", "Clear terminal"))
	mClear.Connect("activate", func() {
		pane.Terminal.Reset(true)
	})
	menu.Append(mClear)

	menu.ShowAll()
	menu.PopupAtPointer(nil)
}

// UpdateSessionForTerminal updates session reference in tab and panes for a terminal
func (tv *TabView) UpdateSessionForTerminal(term *vte.Terminal, newSess *session.Session) {
	for _, item := range tv.items {
		for _, pane := range item.Panes {
			if pane.Terminal == term {
				pane.cancelPendingActivity()
				pane.Session = newSess
				pane.HasUnreadActivity = false
				if item.Session == nil || item.Panes[0] == pane {
					item.Session = newSess
				}
				if item == tv.GetCurrentTab() && item.FocusedPane == pane && tv.OnTabChanged != nil {
					tv.lastActiveSession = newSess
					tv.OnTabChanged(newSess)
				}
				tv.UpdateTabTitle(item)
				tv.UpdatePaneBorders(item)
				return
			}
		}
	}
}

func (tv *TabView) buildSplitSubmenu(currentTab *TabItem, sess *session.Session, vertical bool) *gtk.Menu {
	sub, _ := gtk.MenuNew()

	mNewTerm, _ := gtk.MenuItemNewWithLabel(i18n.T("Новый терминал", "New terminal"))
	mNewTerm.Connect("activate", func() {
		if tv.OnSplitRequested != nil {
			targetSess := sess
			if currentTab != nil && currentTab.FocusedPane != nil && currentTab.FocusedPane.Session != nil {
				targetSess = currentTab.FocusedPane.Session
			}
			tv.OnSplitRequested(targetSess, vertical)
		}
	})
	sub.Append(mNewTerm)

	mPickHost, _ := gtk.MenuItemNewWithLabel(i18n.T("Выбрать другой хост (SSH/RDP/VNC)...", "Split with another host (SSH/RDP/VNC)..."))
	mPickHost.Connect("activate", func() {
		if tv.OnSplitWithHostRequested != nil {
			tv.OnSplitWithHostRequested(currentTab, nil, vertical)
		}
	})
	sub.Append(mPickHost)

	var otherTabs []*TabItem
	for _, t := range tv.items {
		if t != currentTab {
			otherTabs = append(otherTabs, t)
		}
	}

	if len(otherTabs) > 0 {
		sep, _ := gtk.SeparatorMenuItemNew()
		sub.Append(sep)

		for _, other := range otherTabs {
			targetOther := other
			title := tv.GetTabTitle(targetOther)
			if title == "" {
				title = "Tab"
			}
			mOther, _ := gtk.MenuItemNewWithLabel(i18n.Tf("Объединить с вкладкой: %s", "Merge with tab: %s", title))
			mOther.Connect("activate", func() {
				_ = tv.MergeTabInto(currentTab, targetOther, vertical)
			})
			sub.Append(mOther)
		}
	}

	return sub
}

// MergeTabInto combines sourceTab into targetTab as a split view, closing sourceTab
func (tv *TabView) MergeTabInto(targetTab, sourceTab *TabItem, vertical bool) error {
	if targetTab == nil || sourceTab == nil || targetTab == sourceTab {
		return fmt.Errorf("invalid tabs for merge")
	}

	targetPane := targetTab.FocusedPane
	if targetPane == nil && len(targetTab.Panes) > 0 {
		targetPane = targetTab.Panes[0]
	}
	if targetPane == nil {
		return fmt.Errorf("no target pane")
	}

	orientation := gtk.ORIENTATION_VERTICAL
	if vertical {
		orientation = gtk.ORIENTATION_HORIZONTAL
	}

	paned, err := gtk.PanedNew(orientation)
	if err != nil {
		return err
	}
	paned.SetWideHandle(true)
	paned.SetHExpand(true)
	paned.SetVExpand(true)

	// Remove sourceTab from Notebook without closing its session
	sourcePageNum := tv.Notebook.PageNum(sourceTab.ContentBox)
	if sourcePageNum >= 0 {
		tv.Notebook.RemovePage(sourcePageNum)
	}

	// Remove sourceTab from tv.items
	newItems := make([]*TabItem, 0, len(tv.items)-1)
	for _, it := range tv.items {
		if it != sourceTab {
			newItems = append(newItems, it)
		}
	}
	tv.items = newItems

	var sourceWidget gtk.IWidget
	if len(sourceTab.Panes) == 1 {
		sourcePane := sourceTab.Panes[0]
		sourceTab.ContentBox.Remove(sourcePane.Box)
		sourcePane.TabItem = targetTab
		if vertical {
			sourcePane.SplitDirection = "vertical"
		} else {
			sourcePane.SplitDirection = "horizontal"
		}
		if targetPane.Session != nil {
			sourcePane.ParentSessionID = targetPane.Session.ID
		}
		targetTab.Panes = append(targetTab.Panes, sourcePane)
		targetTab.FocusedPane = sourcePane
		sourceWidget = sourcePane.Box
	} else {
		for _, p := range sourceTab.Panes {
			p.TabItem = targetTab
			targetTab.Panes = append(targetTab.Panes, p)
		}
		if sourceTab.FocusedPane != nil {
			targetTab.FocusedPane = sourceTab.FocusedPane
		}
		sourceWidget = sourceTab.ContentBox
	}

	parentObj, pErr := targetPane.Box.GetParent()
	if pErr != nil || parentObj == nil {
		return fmt.Errorf("cannot get parent of target pane: %v", pErr)
	}

	if areWidgetsEqual(parentObj, targetTab.ContentBox) {
		targetTab.ContentBox.Remove(targetPane.Box)
		paned.Pack1(targetPane.Box, true, false)
		paned.Pack2(sourceWidget, true, false)
		targetTab.ContentBox.PackStart(paned, true, true, 0)
	} else {
		parentPaned := toPaned(parentObj)
		c1, _ := parentPaned.GetChild1()
		if c1 != nil && areWidgetsEqual(c1, targetPane.Box) {
			parentPaned.Remove(targetPane.Box)
			paned.Pack1(targetPane.Box, true, false)
			paned.Pack2(sourceWidget, true, false)
			parentPaned.Pack1(paned, true, false)
		} else {
			parentPaned.Remove(targetPane.Box)
			paned.Pack1(targetPane.Box, true, false)
			paned.Pack2(sourceWidget, true, false)
			parentPaned.Pack2(paned, true, false)
		}
	}

	paned.Connect("size-allocate", func() {
		if vertical {
			w := paned.GetAllocatedWidth()
			if w > 40 && paned.GetPosition() <= 10 {
				paned.SetPosition(w / 2)
			}
		} else {
			h := paned.GetAllocatedHeight()
			if h > 40 && paned.GetPosition() <= 10 {
				paned.SetPosition(h / 2)
			}
		}
	})

	targetTab.ContentBox.ShowAll()
	tv.UpdateTabTitle(targetTab)
	tv.UpdatePaneBorders(targetTab)
	if targetTab.FocusedPane != nil && targetTab.FocusedPane.Terminal != nil {
		targetTab.FocusedPane.Terminal.GrabFocus()
		if tv.OnTabChanged != nil && targetTab.FocusedPane.Session != nil {
			tv.lastActiveSession = targetTab.FocusedPane.Session
			tv.OnTabChanged(targetTab.FocusedPane.Session)
		}
	}

	return nil
}

// SyncItemsWithNotebook synchronizes tv.items order with actual Notebook page order
func (tv *TabView) SyncItemsWithNotebook() {
	nPages := tv.Notebook.GetNPages()
	newItems := make([]*TabItem, 0, len(tv.items))
	for i := 0; i < nPages; i++ {
		page, err := tv.Notebook.GetNthPage(i)
		if err != nil || page == nil {
			continue
		}
		if tv.plusContent != nil && areWidgetsEqual(tv.plusContent, page) {
			continue
		}
		for _, item := range tv.items {
			if areWidgetsEqual(item.ContentBox, page) {
				newItems = append(newItems, item)
				break
			}
		}
	}
	if len(newItems) == len(tv.items) {
		tv.items = newItems
		for idx, it := range tv.items {
			it.TargetTabIndex = idx
		}
	}
}

// ReorderTabsByTargetIndex sorts existing tabs by TargetTabIndex in the Notebook
func (tv *TabView) ReorderTabsByTargetIndex() {
	if len(tv.items) <= 1 {
		return
	}
	tv.isReordering = true
	defer func() {
		tv.isReordering = false
	}()

	sort.SliceStable(tv.items, func(i, j int) bool {
		return tv.items[i].TargetTabIndex < tv.items[j].TargetTabIndex
	})

	for i, it := range tv.items {
		tv.Notebook.ReorderChild(it.ContentBox, i)
	}

	if tv.plusContent != nil && tv.hasPlusTab {
		tv.Notebook.ReorderChild(tv.plusContent, -1)
	}
}

