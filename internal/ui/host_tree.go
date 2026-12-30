package ui

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
	"github.com/gotk3/gotk3/pango"
)

const (
	ColID       = 0
	ColName     = 1
	ColIcon     = 2
	ColType     = 3 // "group" or "host"
	ColProtocol = 4
)

// HostTree represents the left-side host and folder navigation tree
type HostTree struct {
	Box                 *gtk.Box
	SearchBar           *HostSearchBar
	TreeView            *gtk.TreeView
	TreeStore           *gtk.TreeStore
	store               *storage.Store
	OnConnectHost       func(host *storage.Host)
	OnWakeHost          func(host *storage.Host)
	OnOpenBrowserTunnel func(host *storage.Host)
	OnManageMCP         func(targetType, targetID, targetName string)
	OnEditHost          func(host *storage.Host)
	OnDeleteHost        func(hostID string)
	OnAddHost           func(parentGroupID string)
	OnAddGroup          func(parentGroupID string)
	OnRenameGroup       func(groupID string)
	OnRenameHost        func(hostID string)
	OnImportOld         func()

	collapsedGroups map[string]bool
	cachedGroups    []storage.Group
	cachedEntries   []hostSearchEntry
	isReloading     bool
}

func NewHostTree(store *storage.Store) (*HostTree, error) {
	box, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 2)
	if err != nil {
		return nil, err
	}
	box.SetMarginStart(4)
	box.SetMarginEnd(2)

	// TreeStore: ID (string), Name (string), Icon (string), Type (string), Protocol (string)
	treeStore, err := gtk.TreeStoreNew(glib.TYPE_STRING, glib.TYPE_STRING, glib.TYPE_STRING, glib.TYPE_STRING, glib.TYPE_STRING)
	if err != nil {
		return nil, err
	}

	treeView, err := gtk.TreeViewNewWithModel(treeStore)
	if err != nil {
		return nil, err
	}
	treeView.SetHeadersVisible(false)
	treeView.SetEnableTreeLines(true)
	if sel, err := treeView.GetSelection(); err == nil {
		sel.SetMode(gtk.SELECTION_MULTIPLE)
	}

	// Column: Icon + Name
	col, _ := gtk.TreeViewColumnNew()
	rPixbuf, _ := gtk.CellRendererPixbufNew()
	rText, _ := gtk.CellRendererTextNew()

	col.PackStart(rPixbuf, false)
	col.AddAttribute(rPixbuf, "icon-name", ColIcon)
	_ = rText.SetProperty("ellipsize", pango.ELLIPSIZE_END)
	col.PackStart(rText, true)
	col.AddAttribute(rText, "text", ColName)

	treeView.AppendColumn(col)

	// Scroll container
	scrolled, _ := gtk.ScrolledWindowNew(nil, nil)
	scrolled.SetPolicy(gtk.POLICY_AUTOMATIC, gtk.POLICY_AUTOMATIC)
	scrolled.SetShadowType(gtk.SHADOW_IN)
	scrolled.Add(treeView)
	box.PackStart(scrolled, true, true, 0)

	ht := &HostTree{
		Box:             box,
		TreeView:        treeView,
		TreeStore:       treeStore,
		store:           store,
		collapsedGroups: make(map[string]bool),
	}

	// Debounced host search bar with protocol/tag filters and history
	ht.SearchBar = NewHostSearchBar(store, func() {
		ht.applyFilter()
	})
	box.PackStart(ht.SearchBar.Box, false, false, 0)
	box.ReorderChild(ht.SearchBar.Box, 0)

	if val, err := store.GetSetting("tree_collapsed_groups"); err == nil && val != "" {
		_ = json.Unmarshal([]byte(val), &ht.collapsedGroups)
	}

	// Drag and Drop (Reordering / moving hosts into folders)
	dndTarget, _ := gtk.TargetEntryNew("application/x-pac-tree-item", 0, 0)
	treeView.DragSourceSet(gdk.BUTTON1_MASK, []gtk.TargetEntry{*dndTarget}, gdk.ACTION_MOVE)
	treeView.DragDestSet(gtk.DEST_DEFAULT_MOTION|gtk.DEST_DEFAULT_DROP, []gtk.TargetEntry{*dndTarget}, gdk.ACTION_MOVE)

	treeView.Connect("drag-motion", func(tv *gtk.TreeView, ctx *gdk.DragContext, x, y int, time uint32) bool {
		path, pos, ok := tv.GetDestRowAtPos(x, y)
		if ok && path != nil {
			if iter, err := ht.TreeStore.GetIter(path); err == nil {
				valType, _ := ht.TreeStore.GetValue(iter, ColType)
				typeStr, _ := valType.GetString()
				if typeStr == "group" {
					pos = gtk.TREE_VIEW_DROP_INTO_OR_AFTER
				}
			}
			tv.SetDragDestRow(path, pos)
		} else {
			tv.SetDragDestRow(nil, 0)
		}
		return false
	})

	treeView.Connect("drag-leave", func(tv *gtk.TreeView, ctx *gdk.DragContext, time uint32) {
		tv.SetDragDestRow(nil, 0)
	})

	treeView.Connect("drag-data-get", func(tv *gtk.TreeView, ctx *gdk.DragContext, data *gtk.SelectionData, info uint, time uint32) {
		items := ht.GetSelectedItems()
		if len(items) == 0 {
			if path, _ := tv.GetCursor(); path != nil {
				if iter, err := ht.TreeStore.GetIter(path); err == nil {
					valType, _ := ht.TreeStore.GetValue(iter, ColType)
					typeStr, _ := valType.GetString()
					valID, _ := ht.TreeStore.GetValue(iter, ColID)
					idStr, _ := valID.GetString()
					if idStr != "" {
						items = append(items, TreeSelectedItem{ID: idStr, Type: typeStr})
					}
				}
			}
		}
		var ids []string
		for _, it := range items {
			ids = append(ids, fmt.Sprintf("%s:%s", it.Type, it.ID))
		}
		data.SetText(strings.Join(ids, ","))
	})

	treeView.Connect("drag-data-received", func(tv *gtk.TreeView, ctx *gdk.DragContext, x, y int, data *gtk.SelectionData, info uint, time uint32) {
		tv.SetDragDestRow(nil, 0)
		payload := data.GetText()
		if payload == "" {
			return
		}

		targetGroupID := ""
		path, pos, ok := tv.GetDestRowAtPos(x, y)
		if !ok || path == nil {
			var p *gtk.TreePath
			p, _, _, _, ok = tv.GetPathAtPos(x, y)
			if ok && p != nil {
				path = p
				pos = gtk.TREE_VIEW_DROP_INTO_OR_AFTER
			}
		}

		if ok && path != nil {
			if iter, err := ht.TreeStore.GetIter(path); err == nil {
				valType, _ := ht.TreeStore.GetValue(iter, ColType)
				typeStr, _ := valType.GetString()
				valID, _ := ht.TreeStore.GetValue(iter, ColID)
				idStr, _ := valID.GetString()

				if typeStr == "group" {
					if idStr == "root" {
						targetGroupID = ""
					} else if pos == gtk.TREE_VIEW_DROP_BEFORE || pos == gtk.TREE_VIEW_DROP_AFTER {
						if g, err := ht.store.GetGroup(idStr); err == nil && g != nil {
							targetGroupID = g.ParentID
						}
					} else {
						// Dropped into or onto folder
						targetGroupID = idStr
					}
				} else if typeStr == "host" {
					if h, err := ht.store.GetHost(idStr); err == nil && h != nil {
						targetGroupID = h.GroupID
					}
				}
			}
		}

		if targetGroupID == "root" {
			targetGroupID = ""
		}

		entries := strings.Split(payload, ",")
		for _, entry := range entries {
			parts := strings.SplitN(entry, ":", 2)
			if len(parts) != 2 {
				continue
			}
			itemType, itemID := parts[0], parts[1]
			if itemType == "host" {
				if h, err := ht.store.GetHost(itemID); err == nil && h != nil {
					h.GroupID = targetGroupID
					_ = ht.store.SaveHost(h)
				}
			} else if itemType == "group" {
				if itemID != "root" && itemID != targetGroupID {
					if g, err := ht.store.GetGroup(itemID); err == nil && g != nil {
						if !isDescendantOf(ht.store, targetGroupID, itemID) {
							g.ParentID = targetGroupID
							_ = ht.store.SaveGroup(g)
						}
					}
				}
			}
		}

		if targetGroupID != "" {
			delete(ht.collapsedGroups, targetGroupID)
			ht.saveCollapsedState()
		}

		// Defer Reload to idle callback to avoid clearing TreeStore while GTK is still finishing the drag event
		glib.IdleAdd(func() {
			ht.Reload()
		})
	})

	treeView.Connect("row-collapsed", func(tv *gtk.TreeView, iter *gtk.TreeIter, path *gtk.TreePath) {
		if ht.isReloading {
			return
		}
		valType, _ := ht.TreeStore.GetValue(iter, ColType)
		typeStr, _ := valType.GetString()
		if typeStr == "group" {
			valID, _ := ht.TreeStore.GetValue(iter, ColID)
			groupID, _ := valID.GetString()
			if groupID != "" {
				ht.collapsedGroups[groupID] = true
				ht.saveCollapsedState()
			}
		}
	})

	treeView.Connect("row-expanded", func(tv *gtk.TreeView, iter *gtk.TreeIter, path *gtk.TreePath) {
		if ht.isReloading {
			return
		}
		valType, _ := ht.TreeStore.GetValue(iter, ColType)
		typeStr, _ := valType.GetString()
		if typeStr == "group" {
			valID, _ := ht.TreeStore.GetValue(iter, ColID)
			groupID, _ := valID.GetString()
			if groupID != "" {
				delete(ht.collapsedGroups, groupID)
				ht.saveCollapsedState()
			}
		}
	})

	// Double click to connect
	treeView.Connect("row-activated", func(tv *gtk.TreeView, path *gtk.TreePath, column *gtk.TreeViewColumn) {
		iter, err := treeStore.GetIter(path)
		if err != nil {
			return
		}
		valType, _ := treeStore.GetValue(iter, ColType)
		typeStr, _ := valType.GetString()
		if typeStr == "host" {
			valID, _ := treeStore.GetValue(iter, ColID)
			hostID, _ := valID.GetString()
			host, err := store.GetHost(hostID)
			if err == nil && ht.OnConnectHost != nil {
				ht.OnConnectHost(host)
			}
		}
	})

	// Keyboard shortcuts (F2: Rename, Delete: Remove)
	treeView.Connect("key-press-event", func(tv *gtk.TreeView, event *gdk.Event) bool {
		keyEvent := gdk.EventKeyNewFromEvent(event)
		switch keyEvent.KeyVal() {
		case gdk.KEY_F2:
			ht.RenameSelected()
			return true
		case gdk.KEY_Delete, gdk.KEY_KP_Delete:
			ht.DeleteSelected()
			return true
		}
		return false
	})

	// Right click context menu and click selection
	treeView.Connect("button-press-event", func(tv *gtk.TreeView, event *gdk.Event) bool {
		tv.GrabFocus()
		btnEvent := gdk.EventButtonNewFromEvent(event)
		if btnEvent.Button() == gdk.BUTTON_PRIMARY {
			path, _, _, _, ok := tv.GetPathAtPos(int(btnEvent.X()), int(btnEvent.Y()))
			if ok && path != nil {
				if sel, err := tv.GetSelection(); err == nil {
					if !sel.PathIsSelected(path) {
						state := btnEvent.State()
						if (state&uint(gdk.CONTROL_MASK)) == 0 && (state&uint(gdk.SHIFT_MASK)) == 0 {
							sel.UnselectAll()
							sel.SelectPath(path)
						}
					}
				}
			}
			return false
		}
		if btnEvent.Button() == gdk.BUTTON_SECONDARY {
			path, _, _, _, ok := tv.GetPathAtPos(int(btnEvent.X()), int(btnEvent.Y()))
			if ok && path != nil {
				if sel, err := tv.GetSelection(); err == nil {
					if !sel.PathIsSelected(path) {
						sel.UnselectAll()
						sel.SelectPath(path)
					}
				}
				iter, _ := treeStore.GetIter(path)
				ht.showContextMenu(iter, btnEvent.Time())
				return true
			} else {
				ht.showContextMenu(nil, btnEvent.Time())
				return true
			}
		}
		return false
	})

	ht.Reload()
	return ht, nil
}

func (ht *HostTree) saveCollapsedState() {
	if data, err := json.Marshal(ht.collapsedGroups); err == nil {
		_ = ht.store.SaveSetting("tree_collapsed_groups", string(data))
	}
}

// Reload loads groups and hosts from database, refreshes the cached search index, and repopulates the tree.
func (ht *HostTree) Reload() {
	groups, err := ht.store.GetAllGroups()
	if err != nil {
		return
	}
	hosts, err := ht.store.GetAllHosts()
	if err != nil {
		return
	}

	entries := make([]hostSearchEntry, len(hosts))
	for i, h := range hosts {
		entries[i] = BuildHostSearchEntry(h)
	}
	ht.cachedGroups = groups
	ht.cachedEntries = entries

	if ht.SearchBar != nil {
		ht.SearchBar.RefreshAvailableTags(entries)
	}
	ht.applyFilter()
}

// applyFilter rebuilds the visible TreeStore from cached in-memory groups/hosts without hitting SQLite.
func (ht *HostTree) applyFilter() {
	ht.isReloading = true
	defer func() {
		ht.isReloading = false
	}()

	ht.TreeStore.Clear()

	query := ""
	protoFilter := "all"
	tagFilter := "all"
	filterActive := false
	if ht.SearchBar != nil {
		query = ht.SearchBar.Query()
		protoFilter = ht.SearchBar.ProtocolFilter()
		tagFilter = ht.SearchBar.TagFilter()
		filterActive = ht.SearchBar.IsActive()
	}

	var matchedHosts []storage.Host
	for _, e := range ht.cachedEntries {
		if !filterActive || MatchesHostFilter(e, query, protoFilter, tagFilter) {
			matchedHosts = append(matchedHosts, e.Host)
		}
	}

	// When filtering, keep only groups that contain at least one matching host (or their ancestors)
	var visibleGroupSet map[string]bool
	if filterActive {
		visibleGroupSet = make(map[string]bool)
		parentByID := make(map[string]string, len(ht.cachedGroups))
		for _, g := range ht.cachedGroups {
			parentByID[g.ID] = g.ParentID
		}
		for _, h := range matchedHosts {
			gid := h.GroupID
			if gid == "" {
				gid = "root"
			}
			for gid != "" {
				if visibleGroupSet[gid] {
					break
				}
				visibleGroupSet[gid] = true
				if gid == "root" {
					break
				}
				gid = parentByID[gid]
			}
		}
		visibleGroupSet["root"] = true
	}

	groupMap := make(map[string]*gtk.TreeIter)

	appendGroup := func(parentIter *gtk.TreeIter, g storage.Group) *gtk.TreeIter {
		iter := ht.TreeStore.Append(parentIter)
		icon := "folder"
		if g.Icon != "" {
			icon = g.Icon
		}
		_ = ht.TreeStore.SetValue(iter, ColID, g.ID)
		groupName := g.Name
		if g.ID == "root" {
			groupName = i18n.T("Все подключения", "All Connections")
		}
		_ = ht.TreeStore.SetValue(iter, ColName, groupName)
		_ = ht.TreeStore.SetValue(iter, ColIcon, icon)
		_ = ht.TreeStore.SetValue(iter, ColType, "group")
		_ = ht.TreeStore.SetValue(iter, ColProtocol, "")
		return iter
	}

	// Multi-pass group insertion to handle arbitrary nesting depth
	var remaining []storage.Group
	for _, g := range ht.cachedGroups {
		if filterActive && !visibleGroupSet[g.ID] {
			continue
		}
		remaining = append(remaining, g)
	}

	for len(remaining) > 0 {
		var nextRemaining []storage.Group
		progress := false

		for _, g := range remaining {
			if g.ID == "root" {
				iter := appendGroup(nil, g)
				groupMap[g.ID] = iter
				progress = true
			} else if g.ParentID == "" || g.ParentID == "root" {
				iter := appendGroup(nil, g)
				groupMap[g.ID] = iter
				progress = true
			} else if parentIter, exists := groupMap[g.ParentID]; exists {
				iter := appendGroup(parentIter, g)
				groupMap[g.ID] = iter
				progress = true
			} else {
				nextRemaining = append(nextRemaining, g)
			}
		}

		if !progress {
			// Orphaned or circular references fallback to root
			for _, g := range nextRemaining {
				iter := appendGroup(nil, g)
				groupMap[g.ID] = iter
			}
			break
		}
		remaining = nextRemaining
	}

	// Add hosts
	for _, h := range matchedHosts {
		parentIter := groupMap[h.GroupID]
		if parentIter == nil {
			parentIter = groupMap["root"]
		}

		iter := ht.TreeStore.Append(parentIter)
		icon := "utilities-terminal"
		switch h.Protocol {
		case storage.ProtoSSH:
			icon = "network-server"
		case storage.ProtoSFTP:
			icon = "folder-remote"
		case storage.ProtoTelnet:
			icon = "network-workgroup"
		case storage.ProtoSerial:
			icon = "media-flash"
		case storage.ProtoLocal:
			icon = "utilities-terminal"
		case storage.ProtoRDP, storage.ProtoVNC:
			icon = "video-display"
		}

		displayName := h.Name
		if strings.TrimSpace(h.Tags) != "" {
			displayName = fmt.Sprintf("%s  [%s]", h.Name, strings.TrimSpace(h.Tags))
		}

		_ = ht.TreeStore.SetValue(iter, ColID, h.ID)
		_ = ht.TreeStore.SetValue(iter, ColName, displayName)
		_ = ht.TreeStore.SetValue(iter, ColIcon, icon)
		_ = ht.TreeStore.SetValue(iter, ColType, "host")
		_ = ht.TreeStore.SetValue(iter, ColProtocol, string(h.Protocol))
	}

	ht.TreeView.ExpandAll()

	// Reapply collapsed state only when not actively filtering
	if !filterActive {
		for gid, collapsed := range ht.collapsedGroups {
			if collapsed {
				if iter, ok := groupMap[gid]; ok && iter != nil {
					if path, err := ht.TreeStore.GetPath(iter); err == nil && path != nil {
						ht.TreeView.CollapseRow(path)
					}
				}
			}
		}
	}
}

type TreeSelectedItem struct {
	ID   string
	Name string
	Type string // "group" or "host"
}

func (ht *HostTree) GetSelectedItems() []TreeSelectedItem {
	sel, err := ht.TreeView.GetSelection()
	if err != nil {
		return nil
	}
	var items []TreeSelectedItem
	sel.SelectedForEach(func(model *gtk.TreeModel, path *gtk.TreePath, iter *gtk.TreeIter) {
		valType, _ := ht.TreeStore.GetValue(iter, ColType)
		typeStr, _ := valType.GetString()
		valID, _ := ht.TreeStore.GetValue(iter, ColID)
		idStr, _ := valID.GetString()
		valName, _ := ht.TreeStore.GetValue(iter, ColName)
		nameStr, _ := valName.GetString()
		if idStr != "" {
			items = append(items, TreeSelectedItem{
				ID:   idStr,
				Name: nameStr,
				Type: typeStr,
			})
		}
	})
	return items
}

// SelectHost highlights and scrolls to the given host ID in the tree without stealing focus.
// If hostID is empty or not found in the tree, the current selection is cleared.
func (ht *HostTree) SelectHost(hostID string) {
	if ht == nil || ht.TreeView == nil || ht.TreeStore == nil {
		return
	}
	sel, err := ht.TreeView.GetSelection()
	if err != nil || sel == nil {
		return
	}
	if hostID == "" {
		sel.UnselectAll()
		return
	}

	var foundPathStr string
	ht.TreeStore.ForEach(func(model *gtk.TreeModel, path *gtk.TreePath, iter *gtk.TreeIter) bool {
		valType, err := model.GetValue(iter, ColType)
		if err != nil || valType == nil {
			return false
		}
		typeStr, err := valType.GetString()
		if err != nil || typeStr != "host" {
			return false
		}
		valID, err := model.GetValue(iter, ColID)
		if err != nil || valID == nil {
			return false
		}
		idStr, err := valID.GetString()
		if err != nil || idStr != hostID {
			return false
		}
		foundPathStr = path.String()
		return true
	})

	if foundPathStr == "" {
		sel.UnselectAll()
		return
	}

	targetPath, err := gtk.TreePathNewFromString(foundPathStr)
	if err != nil || targetPath == nil {
		return
	}
	if sel.CountSelectedRows() == 1 && sel.PathIsSelected(targetPath) {
		return
	}

	prevReloading := ht.isReloading
	ht.isReloading = true
	ht.TreeView.ExpandToPath(targetPath)
	ht.isReloading = prevReloading

	sel.UnselectAll()
	sel.SelectPath(targetPath)
	ht.TreeView.ScrollToCell(targetPath, nil, false, 0, 0)
}

func (ht *HostTree) RenameSelected() {
	items := ht.GetSelectedItems()
	if len(items) == 0 {
		return
	}
	item := items[0]
	if item.Type == "host" {
		if ht.OnRenameHost != nil {
			ht.OnRenameHost(item.ID)
		}
	} else if item.Type == "group" {
		if item.ID != "root" && ht.OnRenameGroup != nil {
			ht.OnRenameGroup(item.ID)
		}
	}
}

func (ht *HostTree) DeleteSelected() {
	items := ht.GetSelectedItems()
	if len(items) == 0 {
		return
	}
	var validItems []TreeSelectedItem
	for _, it := range items {
		if it.ID != "root" {
			validItems = append(validItems, it)
		}
	}
	if len(validItems) == 0 {
		return
	}

	var confirmMsg string
	if len(validItems) == 1 {
		confirmMsg = i18n.Tf("Вы уверены, что хотите удалить '%s'?", "Are you sure you want to delete '%s'?", validItems[0].Name)
	} else {
		confirmMsg = i18n.Tf("Вы уверены, что хотите удалить выбранные элементы (%d шт.)?", "Are you sure you want to delete selected items (%d)?", len(validItems))
	}

	dlg := gtk.MessageDialogNew(nil, gtk.DIALOG_MODAL, gtk.MESSAGE_QUESTION, gtk.BUTTONS_YES_NO, "%s", confirmMsg)
	resp := dlg.Run()
	dlg.Destroy()

	if resp == gtk.RESPONSE_YES {
		var delErrors []string
		for _, it := range validItems {
			if it.Type == "host" {
				if err := ht.store.DeleteHost(it.ID); err != nil {
					delErrors = append(delErrors, fmt.Sprintf("%s: %v", it.Name, err))
				}
			} else if it.Type == "group" {
				if err := ht.store.DeleteGroup(it.ID); err != nil {
					delErrors = append(delErrors, fmt.Sprintf("%s: %v", it.Name, err))
				}
			}
		}
		if len(delErrors) > 0 {
			errMsg := i18n.Tf("Ошибки при удалении:\n\n%s", "Errors while deleting:\n\n%s", strings.Join(delErrors, "\n"))
			errDlg := gtk.MessageDialogNew(nil, gtk.DIALOG_MODAL, gtk.MESSAGE_ERROR, gtk.BUTTONS_OK, "%s", errMsg)
			errDlg.SetTitle(i18n.T("Ошибка удаления", "Deletion Error"))
			errDlg.Run()
			errDlg.Destroy()
		}
		ht.Reload()
	}
}

func (ht *HostTree) showContextMenu(iter *gtk.TreeIter, eventTime uint32) {
	selectedItems := ht.GetSelectedItems()
	if len(selectedItems) > 1 {
		menu, _ := gtk.MenuNew()

		var selectedHostIDs []string
		for _, it := range selectedItems {
			if it.Type == "host" {
				selectedHostIDs = append(selectedHostIDs, it.ID)
			}
		}
		if len(selectedHostIDs) >= 2 {
			mBulk, _ := gtk.MenuItemNewWithLabel(i18n.Tf("Массовое редактирование (%d хостов)...", "Bulk Edit (%d hosts)...", len(selectedHostIDs)))
			mBulk.Connect("activate", func() {
				var win *gtk.Window
				if tl, err := ht.TreeView.GetToplevel(); err == nil {
					if w, ok := tl.(*gtk.Window); ok {
						win = w
					}
				}
				ShowBulkEditHostsDialog(win, ht.store, selectedHostIDs, func() {
					ht.Reload()
				})
			})
			menu.Append(mBulk)

			sep, _ := gtk.SeparatorMenuItemNew()
			menu.Append(sep)
		}

		mDel, _ := gtk.MenuItemNewWithLabel(i18n.Tf("Удалить выбранные элементы (%d шт.) (Delete)", "Delete selected items (%d) (Delete)", len(selectedItems)))
		mDel.Connect("activate", func() {
			ht.DeleteSelected()
		})
		menu.Append(mDel)
		menu.ShowAll()
		menu.PopupAtPointer(nil)
		return
	}

	typeStr := "group"
	idStr := "root"
	if iter != nil {
		if valType, err := ht.TreeStore.GetValue(iter, ColType); err == nil && valType != nil {
			typeStr, _ = valType.GetString()
		}
		if valID, err := ht.TreeStore.GetValue(iter, ColID); err == nil && valID != nil {
			idStr, _ = valID.GetString()
		}
	}

	menu, _ := gtk.MenuNew()

	if typeStr == "host" {
		host, err := ht.store.GetHost(idStr)
		if err != nil {
			return
		}

		// Connect item
		mConnect, _ := gtk.MenuItemNewWithLabel(i18n.T("Подключиться", "Connect"))
		mConnect.Connect("activate", func() {
			if ht.OnConnectHost != nil {
				ht.OnConnectHost(host)
			}
		})
		menu.Append(mConnect)

		if strings.TrimSpace(host.WoLMAC) != "" {
			mWake, _ := gtk.MenuItemNewWithLabel(i18n.T("⚡ Разбудить (Wake-on-LAN)", "⚡ Wake up (Wake-on-LAN)"))
			mWake.Connect("activate", func() {
				if ht.OnWakeHost != nil {
					ht.OnWakeHost(host)
				}
			})
			menu.Append(mWake)
		}

		if host.Protocol == storage.ProtoSSH {
			mBrowser, _ := gtk.MenuItemNewWithLabel(i18n.T("🌐 Открыть браузер через туннель...", "🌐 Open Browser via Tunnel..."))
			mBrowser.Connect("activate", func() {
				if ht.OnOpenBrowserTunnel != nil {
					ht.OnOpenBrowserTunnel(host)
				}
			})
			menu.Append(mBrowser)

			mMCP, _ := gtk.MenuItemNewWithLabel(i18n.T("🤖 MCP-доступ для AI-агента...", "🤖 MCP Access for AI Agent..."))
			mMCP.Connect("activate", func() {
				if ht.OnManageMCP != nil {
					ht.OnManageMCP("host", host.ID, host.Name)
				}
			})
			menu.Append(mMCP)
		}

		// Edit item
		mEdit, _ := gtk.MenuItemNewWithLabel(i18n.T("Свойства / Редактировать", "Properties / Edit"))
		mEdit.Connect("activate", func() {
			if ht.OnEditHost != nil {
				ht.OnEditHost(host)
			}
		})
		menu.Append(mEdit)

		// Rename item (F2)
		mRename, _ := gtk.MenuItemNewWithLabel(i18n.T("Переименовать (F2)", "Rename (F2)"))
		mRename.Connect("activate", func() {
			ht.RenameSelected()
		})
		menu.Append(mRename)

		// Duplicate item
		mDup, _ := gtk.MenuItemNewWithLabel(i18n.T("Дублировать хост", "Duplicate Host"))
		mDup.Connect("activate", func() {
			dup := *host
			dup.ID = fmt.Sprintf("host-%d", eventTime)
			dup.Name = host.Name + i18n.T(" (копия)", " (copy)")
			_ = ht.store.SaveHost(&dup)
			ht.Reload()
		})
		menu.Append(mDup)

		sep, _ := gtk.SeparatorMenuItemNew()
		menu.Append(sep)

		// Delete item
		mDel, _ := gtk.MenuItemNewWithLabel(i18n.T("Удалить (Delete)", "Delete (Delete)"))
		mDel.Connect("activate", func() {
			ht.DeleteSelected()
		})
		menu.Append(mDel)

	} else {
		// Group context menu
		mAddHost, _ := gtk.MenuItemNewWithLabel(i18n.T("Добавить новое подключение", "Add New Connection"))
		mAddHost.Connect("activate", func() {
			if ht.OnAddHost != nil {
				ht.OnAddHost(idStr)
			}
		})
		menu.Append(mAddHost)

		groupLabel := i18n.T("Создать подпапку", "Create Subfolder")
		if idStr == "root" {
			groupLabel = i18n.T("Создать папку", "Create Folder")
		}
		mAddGroup, _ := gtk.MenuItemNewWithLabel(groupLabel)
		mAddGroup.Connect("activate", func() {
			if ht.OnAddGroup != nil {
				ht.OnAddGroup(idStr)
			}
		})
		menu.Append(mAddGroup)

		sepImp, _ := gtk.SeparatorMenuItemNew()
		menu.Append(sepImp)

		mImportOld, _ := gtk.MenuItemNewWithLabel(i18n.T("Импорт из Ásbrú v6 (asbru.conf)...", "Import from Ásbrú v6 (asbru.conf)..."))
		mImportOld.Connect("activate", func() {
			if ht.OnImportOld != nil {
				ht.OnImportOld()
			}
		})
		menu.Append(mImportOld)

		if idStr != "root" {
			groupName := idStr
			if g, gErr := ht.store.GetGroup(idStr); gErr == nil && g != nil {
				groupName = g.Name
			}
			mGroupMCP, _ := gtk.MenuItemNewWithLabel(i18n.T("🤖 MCP-доступ к папке для AI-агента...", "🤖 MCP Access for Folder (AI Agent)..."))
			mGroupMCP.Connect("activate", func() {
				if ht.OnManageMCP != nil {
					ht.OnManageMCP("group", idStr, groupName)
				}
			})
			menu.Append(mGroupMCP)

			sep, _ := gtk.SeparatorMenuItemNew()
			menu.Append(sep)

			mRenameGroup, _ := gtk.MenuItemNewWithLabel(i18n.T("Переименовать папку (F2)", "Rename Folder (F2)"))
			mRenameGroup.Connect("activate", func() {
				ht.RenameSelected()
			})
			menu.Append(mRenameGroup)

			mDelGroup, _ := gtk.MenuItemNewWithLabel(i18n.T("Удалить папку (Delete)", "Delete Folder (Delete)"))
			mDelGroup.Connect("activate", func() {
				ht.DeleteSelected()
			})
			menu.Append(mDelGroup)
		}
	}

	menu.ShowAll()
	menu.PopupAtPointer(nil)
}

func isDescendantOf(store *storage.Store, candidateGroupID, ancestorGroupID string) bool {
	curr := candidateGroupID
	for curr != "" && curr != "root" {
		if curr == ancestorGroupID {
			return true
		}
		g, err := store.GetGroup(curr)
		if err != nil || g == nil {
			break
		}
		curr = g.ParentID
	}
	return false
}
