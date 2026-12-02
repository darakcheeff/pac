package ui

import (
	"sync"
	"time"

	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/gtk"
	"github.com/gotk3/gotk3/pango"
)

// NotesPanel represents the right-side collapsible session notes panel
type NotesPanel struct {
	Box            *gtk.Box
	TextView       *gtk.TextView
	TextBuffer     *gtk.TextBuffer
	HeaderLabel    *gtk.Label
	currentSession *session.Session
	store          *storage.Store
	saveTimer      *time.Timer
	isUpdating     bool
	lastSavedText  string
	mu             sync.Mutex
}

func NewNotesPanel(store *storage.Store) (*NotesPanel, error) {
	box, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 4)
	if err != nil {
		return nil, err
	}
	box.SetMarginStart(6)
	box.SetMarginEnd(6)
	box.SetMarginTop(6)
	box.SetMarginBottom(6)
	box.SetSizeRequest(10, -1)

	// Header Bar
	headerBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	titleLabel, _ := gtk.LabelNew(i18n.T("Заметки к вкладке", "Tab Notes"))
	titleLabel.SetHAlign(gtk.ALIGN_START)
	titleLabel.SetHExpand(true)
	titleLabel.SetEllipsize(pango.ELLIPSIZE_END)
	titleLabel.SetMaxWidthChars(15)

	clearBtn, _ := gtk.ButtonNewFromIconName("edit-clear-symbolic", gtk.ICON_SIZE_BUTTON)
	clearBtn.SetTooltipText(i18n.T("Очистить текст заметки", "Clear notes"))

	headerBox.PackStart(titleLabel, true, true, 0)
	headerBox.PackEnd(clearBtn, false, false, 0)
	box.PackStart(headerBox, false, false, 0)

	// Scrollable Text View
	scrolled, _ := gtk.ScrolledWindowNew(nil, nil)
	scrolled.SetPolicy(gtk.POLICY_AUTOMATIC, gtk.POLICY_AUTOMATIC)
	scrolled.SetShadowType(gtk.SHADOW_IN)
	scrolled.SetVExpand(true)

	textView, _ := gtk.TextViewNew()
	textView.SetWrapMode(gtk.WRAP_WORD_CHAR)
	textView.SetLeftMargin(6)
	textView.SetRightMargin(6)
	textView.SetTopMargin(6)
	textView.SetBottomMargin(6)

	buf, _ := textView.GetBuffer()
	scrolled.Add(textView)
	box.PackStart(scrolled, true, true, 0)

	np := &NotesPanel{
		Box:         box,
		TextView:    textView,
		TextBuffer:  buf,
		HeaderLabel: titleLabel,
		store:       store,
	}

	// Auto-save on change (debounced 500ms) with diff check
	buf.Connect("changed", func() {
		if !np.isUpdating {
			np.scheduleAutoSave()
		}
	})

	clearBtn.Connect("clicked", func() {
		np.TextBuffer.SetText("")
	})

	box.ShowAll()
	return np, nil
}

// LoadSessionNotes loads notes for the active open session tab
func (np *NotesPanel) LoadSessionNotes(sess *session.Session) {
	np.mu.Lock()
	np.currentSession = sess
	np.isUpdating = true
	np.mu.Unlock()

	defer func() {
		np.mu.Lock()
		np.isUpdating = false
		np.mu.Unlock()
	}()

	if sess == nil {
		np.mu.Lock()
		np.lastSavedText = ""
		np.mu.Unlock()
		np.HeaderLabel.SetText(i18n.T("Заметки (нет открытых вкладок)", "Notes (no active tabs)"))
		np.TextBuffer.SetText("")
		np.TextView.SetSensitive(false)
		return
	}

	np.mu.Lock()
	np.lastSavedText = sess.Notes
	np.mu.Unlock()
	np.TextView.SetSensitive(true)
	np.HeaderLabel.SetText(i18n.Tf("Заметки: %s", "Notes: %s", sess.Title))
	np.TextBuffer.SetText(sess.Notes)
}

func (np *NotesPanel) scheduleAutoSave() {
	np.mu.Lock()
	defer np.mu.Unlock()

	if np.currentSession == nil {
		return
	}

	startIter := np.TextBuffer.GetStartIter()
	endIter := np.TextBuffer.GetEndIter()
	text, _ := np.TextBuffer.GetText(startIter, endIter, true)

	if text == np.lastSavedText {
		// No change, do not write to disk
		return
	}
	np.currentSession.Notes = text

	if np.saveTimer != nil {
		np.saveTimer.Stop()
	}

	sess := np.currentSession
	np.saveTimer = time.AfterFunc(500*time.Millisecond, func() {
		np.mu.Lock()
		if sess.Host == nil || text == np.lastSavedText {
			np.mu.Unlock()
			return
		}
		np.lastSavedText = text
		hostID := sess.Host.ID
		np.mu.Unlock()

		_ = np.store.SaveNote(hostID, text)
	})
}
