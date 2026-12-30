package ui

import (
	"fmt"

	"github.com/darakcheeff/pac/internal/session"
	"github.com/gotk3/gotk3/gtk"
)

// SetTabPinned toggles pinned state on a tab: shows 📌 icon, hides close button,
// and protects the tab from middle-click, Close Others, and Close All.
func (tv *TabView) SetTabPinned(item *TabItem, pinned bool) {
	if tv == nil || item == nil {
		return
	}
	item.IsPinned = pinned
	if item.CloseBtn != nil {
		item.CloseBtn.SetVisible(!pinned)
		item.CloseBtn.SetNoShowAll(pinned)
	}
	tv.UpdateTabTitle(item)
	if tv.OnTabReordered != nil {
		tv.OnTabReordered()
	}
}

// TogglePinTab flips the pinned state of a tab.
func (tv *TabView) TogglePinTab(item *TabItem) {
	if item == nil {
		return
	}
	tv.SetTabPinned(item, !item.IsPinned)
}

// SplitPaneWithWidget splits a tab with any arbitrary GTK widget (e.g., an embedded RDP/VNC
// gtk.Socket or custom view), enabling mixed-protocol split layouts alongside VTE terminals.
func (tv *TabView) SplitPaneWithWidget(item *TabItem, targetPane *TerminalPane, newSess *session.Session, contentWidget gtk.IWidget, vertical bool) error {
	if item == nil || contentWidget == nil {
		return fmt.Errorf("invalid tab or widget")
	}

	paneBox, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 0)
	if err != nil {
		return err
	}
	paneBox.SetHExpand(true)
	paneBox.SetVExpand(true)
	paneBox.PackStart(contentWidget, true, true, 0)

	newPane := &TerminalPane{
		Session:           newSess,
		Terminal:          nil, // Non-VTE embedded widget (RDP/VNC)
		Box:               paneBox,
		TabItem:           item,
		HasUnsavedChanges: true,
	}

	if targetPane == nil {
		targetPane = item.FocusedPane
		if targetPane == nil && len(item.Panes) > 0 {
			targetPane = item.Panes[0]
		}
	}

	var orientation gtk.Orientation
	if vertical {
		orientation = gtk.ORIENTATION_HORIZONTAL // Left / Right
	} else {
		orientation = gtk.ORIENTATION_VERTICAL // Top / Bottom
	}

	paned, err := gtk.PanedNew(orientation)
	if err != nil {
		return err
	}
	paned.SetHExpand(true)
	paned.SetVExpand(true)

	if targetPane != nil && targetPane.Box != nil {
		parentObj, pErr := targetPane.Box.GetParent()
		if pErr == nil && parentObj != nil {
			if parentPaned, ok := parentObj.(*gtk.Paned); ok {
				c1, _ := parentPaned.GetChild1()
				if c1 != nil && areWidgetsEqual(c1, targetPane.Box) {
					parentPaned.Remove(targetPane.Box)
					parentPaned.Pack1(paned, true, false)
				} else {
					parentPaned.Remove(targetPane.Box)
					parentPaned.Pack2(paned, true, false)
				}
			} else if parentBox, ok := parentObj.(*gtk.Box); ok {
				parentBox.Remove(targetPane.Box)
				parentBox.PackStart(paned, true, true, 0)
			} else {
				removeWidgetFromParent(targetPane.Box)
				item.ContentBox.PackStart(paned, true, true, 0)
			}
			paned.Pack1(targetPane.Box, true, false)
			paned.Pack2(paneBox, true, false)
		} else {
			item.ContentBox.PackStart(paneBox, true, true, 0)
		}
	} else {
		item.ContentBox.PackStart(paneBox, true, true, 0)
	}

	if targetPane != nil && targetPane.Session != nil {
		newPane.ParentSessionID = targetPane.Session.ID
	}
	if vertical {
		newPane.SplitDirection = "vertical"
	} else {
		newPane.SplitDirection = "horizontal"
	}

	item.Panes = append(item.Panes, newPane)
	item.FocusedPane = newPane
	tv.UpdateTabTitle(item)
	tv.UpdatePaneBorders(item)
	item.ContentBox.ShowAll()
	return nil
}
