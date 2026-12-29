package ui

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/engine/sftp"
	"github.com/darakcheeff/pac/internal/engine/watcher"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
	"github.com/gotk3/gotk3/pango"
)

const (
	SFTPColName    = 0
	SFTPColSize    = 1
	SFTPColTime    = 2
	SFTPColMode    = 3
	SFTPColIsDir   = 4
	SFTPColIcon    = 5
	SFTPColRawSize = 6
	SFTPColRawTime = 7
	SFTPColPath    = 8
)

// SFTPPanel represents the MobaXterm-style SFTP file browser panel
// SessionTransferState tracks an ongoing transfer for a specific session
type SessionTransferState struct {
	IsTransferring  bool
	TransferType    string // "upload", "download", "download_multi"
	FileName        string
	Fraction        float64
	Speed           float64
	StatusText      string
	CancelFunc      context.CancelFunc
	uiUpdatePending int32
}

// SessionSFTPData maintains isolated SFTP browsing state per tab session
type SessionSFTPData struct {
	Client      *sftp.Client
	HostID      string
	CurrentPath string
	Items       []sftp.FileItem
	Transfer    SessionTransferState
	LastStatus  string
	IsLoading   bool
}

// SFTPPanel represents the MobaXterm-style SFTP file browser panel
type SFTPPanel struct {
	Box           *gtk.Box
	PathEntry     *gtk.Entry
	TreeView      *gtk.TreeView
	ListStore     *gtk.ListStore
	ProgressBar   *gtk.ProgressBar
	CancelBtn     *gtk.Button
	ProgressBox   *gtk.Box
	StatusLabel   *gtk.Label
	UploadBtn     *gtk.Button
	DownloadBtn   *gtk.Button
	client        *sftp.Client
	watcherMgr    *watcher.RemoteEditManager
	currentHostID string
	currentSessID string
	editorPref    string
	lastLocalDir  string
	sessions      map[string]*SessionSFTPData
	sessMu        sync.Mutex
}

func NewSFTPPanel(watcherMgr *watcher.RemoteEditManager) (*SFTPPanel, error) {
	box, err := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 2)
	if err != nil {
		return nil, err
	}
	box.SetMarginStart(4)
	box.SetMarginEnd(2)

	// Top toolbar (Path + Action buttons)
	topBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 2)
	topBox.SetMarginStart(2)
	topBox.SetMarginEnd(2)
	topBox.SetMarginTop(2)

	upBtn, _ := gtk.ButtonNewFromIconName("go-up-symbolic", gtk.ICON_SIZE_BUTTON)
	upBtn.SetTooltipText(i18n.T("Перейти в родительский каталог (Вверх)", "Go to parent directory (Up)"))
	topBox.PackStart(upBtn, false, false, 0)

	refreshBtn, _ := gtk.ButtonNewFromIconName("view-refresh-symbolic", gtk.ICON_SIZE_BUTTON)
	refreshBtn.SetTooltipText(i18n.T("Обновить список файлов и папок (F5)", "Refresh files and folders (F5)"))
	topBox.PackStart(refreshBtn, false, false, 0)

	mkdirBtn, _ := gtk.ButtonNewFromIconName("folder-new-symbolic", gtk.ICON_SIZE_BUTTON)
	mkdirBtn.SetTooltipText(i18n.T("Создать новую папку на сервере (F7)", "Create new folder on server (F7)"))
	topBox.PackStart(mkdirBtn, false, false, 0)

	uploadBtn, _ := gtk.ButtonNew()
	uploadBtn.SetImage(GetUploadImage(true))
	uploadBtn.SetTooltipText(i18n.T("Выгрузить файлы на сервер (Upload)", "Upload files to server"))
	topBox.PackStart(uploadBtn, false, false, 0)

	downloadBtn, _ := gtk.ButtonNew()
	downloadBtn.SetImage(GetDownloadImage(true))
	downloadBtn.SetTooltipText(i18n.T("Скачать выбранный файл (Download)", "Download selected file"))
	topBox.PackStart(downloadBtn, false, false, 0)

	pathEntry, _ := gtk.EntryNew()
	pathEntry.SetPlaceholderText("/remote/path")
	pathEntry.SetTooltipText(i18n.T("Текущий путь на удаленном сервере (введите путь и нажмите Enter)", "Current remote path (enter path and press Enter)"))
	pathEntry.SetHExpand(true)
	pathEntry.SetWidthChars(5)
	topBox.PackStart(pathEntry, true, true, 0)

	box.PackStart(topBox, false, false, 0)

	// File List TreeView: Name, Size, ModTime, Mode, IsDir, Icon, RawSize, RawTime
	listStore, _ := gtk.ListStoreNew(
		glib.TYPE_STRING,  // SFTPColName
		glib.TYPE_STRING,  // SFTPColSize
		glib.TYPE_STRING,  // SFTPColTime
		glib.TYPE_STRING,  // SFTPColMode
		glib.TYPE_BOOLEAN, // SFTPColIsDir
		glib.TYPE_STRING,  // SFTPColIcon
		glib.TYPE_INT64,   // SFTPColRawSize
		glib.TYPE_INT64,   // SFTPColRawTime
		glib.TYPE_STRING,  // SFTPColPath
	)

	// Configure sort functions: folders always grouped at the top!
	listStore.SetSortFunc(SFTPColName, func(model *gtk.TreeModel, a, b *gtk.TreeIter) int {
		vDirA, _ := model.GetValue(a, SFTPColIsDir)
		vDirB, _ := model.GetValue(b, SFTPColIsDir)
		isDirA, _ := vDirA.GoValue()
		isDirB, _ := vDirB.GoValue()
		if isDirA.(bool) && !isDirB.(bool) {
			return -1
		}
		if !isDirA.(bool) && isDirB.(bool) {
			return 1
		}
		vNameA, _ := model.GetValue(a, SFTPColName)
		vNameB, _ := model.GetValue(b, SFTPColName)
		nA, _ := vNameA.GetString()
		nB, _ := vNameB.GetString()
		return strings.Compare(strings.ToLower(nA), strings.ToLower(nB))
	})

	listStore.SetSortFunc(SFTPColSize, func(model *gtk.TreeModel, a, b *gtk.TreeIter) int {
		vDirA, _ := model.GetValue(a, SFTPColIsDir)
		vDirB, _ := model.GetValue(b, SFTPColIsDir)
		isDirA, _ := vDirA.GoValue()
		isDirB, _ := vDirB.GoValue()
		if isDirA.(bool) && !isDirB.(bool) {
			return -1
		}
		if !isDirA.(bool) && isDirB.(bool) {
			return 1
		}
		if isDirA.(bool) && isDirB.(bool) {
			vNameA, _ := model.GetValue(a, SFTPColName)
			vNameB, _ := model.GetValue(b, SFTPColName)
			nA, _ := vNameA.GetString()
			nB, _ := vNameB.GetString()
			return strings.Compare(strings.ToLower(nA), strings.ToLower(nB))
		}
		vSizeA, _ := model.GetValue(a, SFTPColRawSize)
		vSizeB, _ := model.GetValue(b, SFTPColRawSize)
		sA, _ := vSizeA.GoValue()
		sB, _ := vSizeB.GoValue()
		rawA := sA.(int64)
		rawB := sB.(int64)
		if rawA < rawB {
			return -1
		} else if rawA > rawB {
			return 1
		}
		return 0
	})

	listStore.SetSortFunc(SFTPColTime, func(model *gtk.TreeModel, a, b *gtk.TreeIter) int {
		vDirA, _ := model.GetValue(a, SFTPColIsDir)
		vDirB, _ := model.GetValue(b, SFTPColIsDir)
		isDirA, _ := vDirA.GoValue()
		isDirB, _ := vDirB.GoValue()
		if isDirA.(bool) && !isDirB.(bool) {
			return -1
		}
		if !isDirA.(bool) && isDirB.(bool) {
			return 1
		}
		vTimeA, _ := model.GetValue(a, SFTPColRawTime)
		vTimeB, _ := model.GetValue(b, SFTPColRawTime)
		tA, _ := vTimeA.GoValue()
		tB, _ := vTimeB.GoValue()
		rawA := tA.(int64)
		rawB := tB.(int64)
		if rawA < rawB {
			return -1
		} else if rawA > rawB {
			return 1
		}
		return 0
	})

	listStore.SetSortColumnId(SFTPColName, gtk.SORT_ASCENDING)

	treeView, _ := gtk.TreeViewNewWithModel(listStore)
	treeView.SetHeadersVisible(true)
	if sel, err := treeView.GetSelection(); err == nil {
		sel.SetMode(gtk.SELECTION_MULTIPLE)
	}

	// Column: Icon + Name
	colName, _ := gtk.TreeViewColumnNew()
	colName.SetTitle(i18n.T("Имя", "Name"))
	colName.SetResizable(true)
	colName.SetExpand(true)
	colName.SetSortColumnID(SFTPColName)
	rPixbuf, _ := gtk.CellRendererPixbufNew()
	rName, _ := gtk.CellRendererTextNew()
	colName.PackStart(rPixbuf, false)
	colName.AddAttribute(rPixbuf, "icon-name", SFTPColIcon)
	_ = rName.SetProperty("ellipsize", pango.ELLIPSIZE_END)
	colName.PackStart(rName, true)
	colName.AddAttribute(rName, "text", SFTPColName)
	treeView.AppendColumn(colName)

	// Column: Size
	rSize, _ := gtk.CellRendererTextNew()
	colSize, _ := gtk.TreeViewColumnNewWithAttribute(i18n.T("Размер", "Size"), rSize, "text", SFTPColSize)
	colSize.SetResizable(true)
	colSize.SetMinWidth(30)
	colSize.SetSortColumnID(SFTPColSize)
	treeView.AppendColumn(colSize)

	// Column: ModTime (Дата изменения)
	rTime, _ := gtk.CellRendererTextNew()
	colTime, _ := gtk.TreeViewColumnNewWithAttribute(i18n.T("Дата изменения", "Date Modified"), rTime, "text", SFTPColTime)
	colTime.SetResizable(true)
	colTime.SetMinWidth(30)
	colTime.SetSortColumnID(SFTPColTime)
	treeView.AppendColumn(colTime)

	// Scrolled container
	scrolled, _ := gtk.ScrolledWindowNew(nil, nil)
	scrolled.SetPolicy(gtk.POLICY_AUTOMATIC, gtk.POLICY_AUTOMATIC)
	scrolled.SetShadowType(gtk.SHADOW_IN)
	scrolled.Add(treeView)
	box.PackStart(scrolled, true, true, 0)

	// Bottom Progress Box
	progressBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 2)
	progressBox.SetMarginStart(4)
	progressBox.SetMarginEnd(4)
	progressBox.SetMarginBottom(4)

	statusLabel, _ := gtk.LabelNew(i18n.T("Готово", "Ready"))
	statusLabel.SetHAlign(gtk.ALIGN_START)
	statusLabel.SetEllipsize(pango.ELLIPSIZE_END)
	progressBox.PackStart(statusLabel, false, false, 0)

	pBar, _ := gtk.ProgressBarNew()
	pBar.SetHExpand(true)

	cancelBtn, _ := gtk.ButtonNew()
	cancelBtn.SetTooltipText(i18n.T("Отменить передачу", "Cancel transfer"))
	cancelBtn.SetRelief(gtk.RELIEF_NONE)
	cancelBtn.SetCanFocus(false)
	cancelLbl, _ := gtk.LabelNew("")
	cancelLbl.SetMarkup("<span color='#e74c3c' font_weight='bold'>✕</span>")
	cancelBtn.Add(cancelLbl)
	cancelBtn.SetNoShowAll(true)
	cancelBtn.SetVisible(false)

	pBarBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	pBarBox.PackStart(pBar, true, true, 0)
	pBarBox.PackStart(cancelBtn, false, false, 0)

	progressBox.PackStart(pBarBox, false, false, 0)
	box.PackEnd(progressBox, false, false, 0)

	panel := &SFTPPanel{
		Box:         box,
		PathEntry:   pathEntry,
		TreeView:    treeView,
		ListStore:   listStore,
		ProgressBar: pBar,
		CancelBtn:   cancelBtn,
		ProgressBox: progressBox,
		StatusLabel: statusLabel,
		UploadBtn:   uploadBtn,
		DownloadBtn: downloadBtn,
		watcherMgr:  watcherMgr,
		sessions:    make(map[string]*SessionSFTPData),
	}

	cancelBtn.Connect("clicked", func() {
		panel.CancelActiveTransfer()
	})

	// Setup Drag and Drop: internal moving into folders + external upload from desktop/file manager
	targetURI, _ := gtk.TargetEntryNew("text/uri-list", 0, 1)
	targetInternal, _ := gtk.TargetEntryNew("application/x-pac-sftp-item", 0, 2)
	treeView.DragSourceSet(gdk.BUTTON1_MASK, []gtk.TargetEntry{*targetInternal}, gdk.ACTION_MOVE)
	treeView.DragDestSet(gtk.DEST_DEFAULT_MOTION|gtk.DEST_DEFAULT_DROP, []gtk.TargetEntry{*targetURI, *targetInternal}, gdk.ACTION_COPY|gdk.ACTION_MOVE)

	treeView.Connect("drag-motion", func(tv *gtk.TreeView, ctx *gdk.DragContext, x, y int, time uint32) bool {
		path, pos, ok := tv.GetDestRowAtPos(x, y)
		if ok && path != nil {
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
		files := panel.getSelectedFiles()
		var names []string
		for _, f := range files {
			names = append(names, f.name)
		}
		data.SetText(strings.Join(names, "\n"))
	})

	treeView.Connect("drag-data-received", func(tv *gtk.TreeView, context *gdk.DragContext, x, y int, data *gtk.SelectionData, info uint, time uint32) {
		tv.SetDragDestRow(nil, 0)
		if panel.client == nil {
			return
		}

		// A. External file drop from desktop / file manager (text/uri-list)
		uris := data.GetURIs()
		if len(uris) == 0 {
			raw := string(data.GetData())
			lines := strings.Split(raw, "\n")
			for _, l := range lines {
				l = strings.TrimSpace(l)
				if strings.HasPrefix(l, "file://") {
					uris = append(uris, l)
				}
			}
		}

		if len(uris) > 0 {
			glib.IdleAdd(func() {
				var localPaths []string
				for _, uStr := range uris {
					uStr = strings.TrimSpace(uStr)
					if uStr == "" {
						continue
					}
					u, err := url.Parse(uStr)
					localPath := ""
					if err == nil && u.Path != "" {
						localPath = filepath.Clean(u.Path)
					} else if strings.HasPrefix(uStr, "file://") {
						localPath = filepath.Clean(strings.TrimPrefix(uStr, "file://"))
					}
					if localPath != "" {
						localPaths = append(localPaths, localPath)
					}
				}
				if len(localPaths) > 0 {
					panel.UploadLocalFiles(localPaths)
				}
			})
			return
		}

		// B. Internal drag & drop to move file/folder into a directory
		text := data.GetText()
		if text == "" {
			return
		}
		path, _, _, _, ok := tv.GetPathAtPos(x, y)
		if !ok || path == nil {
			return
		}
		iter, err := listStore.GetIter(path)
		if err != nil {
			return
		}
		valIsDir, _ := listStore.GetValue(iter, SFTPColIsDir)
		isDirVal, _ := valIsDir.GoValue()
		if isDir, ok := isDirVal.(bool); ok && isDir {
			valName, _ := listStore.GetValue(iter, SFTPColName)
			targetFolder, _ := valName.GetString()
			if targetFolder == "" || targetFolder == "." || targetFolder == ".." {
				return
			}
			currDir := panel.GetCurrentDir()
			valPath, _ := listStore.GetValue(iter, SFTPColPath)
			destDir, _ := valPath.GetString()
			if destDir == "" {
				destDir = joinRemotePath(currDir, targetFolder)
			}
			go func() {
				lines := strings.Split(text, "\n")
				var hadError bool
				for _, l := range lines {
					fName := strings.TrimSpace(l)
					baseName := remoteBaseName(fName)
					if baseName != "" && baseName != targetFolder {
						oldPath := joinRemotePath(currDir, baseName)
						newPath := joinRemotePath(destDir, baseName)
						if err := panel.client.Rename(oldPath, newPath); err != nil {
							hadError = true
							log.Printf("[SFTP] Error moving %s -> %s: %v", oldPath, newPath, err)
						}
					}
				}
				glib.IdleAdd(func() {
					panel.LoadDirectory(currDir)
					if hadError {
						panel.StatusLabel.SetText(i18n.T("Ошибка при перемещении некоторых файлов", "Error moving some files"))
					}
				})
			}()
		}
	})

	// Double click row action
	treeView.Connect("row-activated", func(tv *gtk.TreeView, path *gtk.TreePath, column *gtk.TreeViewColumn) {
		iter, err := listStore.GetIter(path)
		if err != nil {
			return
		}
		valName, _ := listStore.GetValue(iter, SFTPColName)
		nameStr, _ := valName.GetString()
		valIsDir, _ := listStore.GetValue(iter, SFTPColIsDir)
		isDirVal, _ := valIsDir.GoValue()
		isDir, _ := isDirVal.(bool)
		valPath, _ := listStore.GetValue(iter, SFTPColPath)
		targetPath, _ := valPath.GetString()
		if targetPath == "" {
			targetPath = joinRemotePath(panel.GetCurrentDir(), nameStr)
		}

		if isDir {
			panel.LoadDirectory(targetPath)
		} else {
			// Remote Edit
			panel.triggerRemoteEdit(targetPath)
		}
	})

	// Keyboard shortcuts (F2: Rename, Delete: Remove, F5: Refresh, F7: New folder)
	treeView.Connect("key-press-event", func(tv *gtk.TreeView, event *gdk.Event) bool {
		keyEvent := gdk.EventKeyNewFromEvent(event)
		switch keyEvent.KeyVal() {
		case gdk.KEY_F2:
			panel.renameSelectedFile()
			return true
		case gdk.KEY_Delete, gdk.KEY_KP_Delete:
			panel.deleteSelectedFiles()
			return true
		case gdk.KEY_F5:
			panel.LoadDirectory(panel.GetCurrentDir())
			return true
		case gdk.KEY_F7:
			panel.showCreateFolderDialog()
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
				iter, _ := listStore.GetIter(path)
				panel.showContextMenu(iter, btnEvent.Time())
				return true
			} else {
				// Empty area right click
				panel.showEmptyAreaContextMenu(btnEvent.Time())
				return true
			}
		}
		return false
	})

	// Top toolbar button actions
	upBtn.Connect("clicked", func() {
		parentDir := parentOf(panel.GetCurrentDir())
		panel.LoadDirectory(parentDir)
	})

	refreshBtn.Connect("clicked", func() {
		panel.LoadDirectory(panel.GetCurrentDir())
	})

	mkdirBtn.Connect("clicked", func() {
		panel.showCreateFolderDialog()
	})

	uploadBtn.Connect("clicked", func() {
		panel.showUploadFileChooser()
	})

	downloadBtn.Connect("clicked", func() {
		files := panel.getSelectedFiles()
		if len(files) == 1 {
			panel.downloadSelectedFile(files[0].iter)
		} else if len(files) > 1 {
			panel.downloadMultipleFiles(files)
		}
	})

	pathEntry.Connect("activate", func() {
		target, _ := pathEntry.GetText()
		if target != "" {
			panel.LoadDirectory(target)
		}
	})

	return panel, nil
}

func (sp *SFTPPanel) populateStore(items []sftp.FileItem) {
	sp.TreeView.SetModel(nil)
	sp.ListStore.Clear()

	for _, item := range items {
		iter := sp.ListStore.Append()
		icon := "text-x-generic"
		sizeStr := formatFileSize(item.Size)
		if item.IsDir {
			icon = "folder"
			sizeStr = "<DIR>"
		}

		_ = sp.ListStore.SetValue(iter, SFTPColName, item.Name)
		_ = sp.ListStore.SetValue(iter, SFTPColSize, sizeStr)
		_ = sp.ListStore.SetValue(iter, SFTPColTime, item.ModTime.Format("2006-01-02 15:04"))
		_ = sp.ListStore.SetValue(iter, SFTPColMode, item.Mode.String())
		_ = sp.ListStore.SetValue(iter, SFTPColIsDir, item.IsDir)
		_ = sp.ListStore.SetValue(iter, SFTPColIcon, icon)
		_ = sp.ListStore.SetValue(iter, SFTPColRawSize, item.Size)
		_ = sp.ListStore.SetValue(iter, SFTPColRawTime, item.ModTime.Unix())
		_ = sp.ListStore.SetValue(iter, SFTPColPath, item.Path)
	}

	sp.TreeView.SetModel(sp.ListStore)
}

// AttachClient attaches active SFTP client for a specific tab session
func (sp *SFTPPanel) AttachClient(sessionID, hostID string, client *sftp.Client, editorPref string) {
	sp.sessMu.Lock()

	if sp.client == client && sp.currentSessID == sessionID && sp.currentHostID == hostID {
		sp.editorPref = editorPref
		sp.sessMu.Unlock()
		return
	}

	sp.currentSessID = sessionID
	sp.currentHostID = hostID
	sp.client = client
	sp.editorPref = editorPref

	if client == nil || sessionID == "" {
		sp.sessMu.Unlock()
		sp.TreeView.SetModel(nil)
		sp.ListStore.Clear()
		sp.TreeView.SetModel(sp.ListStore)
		sp.PathEntry.SetText("")
		sp.ProgressBar.SetFraction(0.0)
		sp.CancelBtn.SetVisible(false)
		sp.StatusLabel.SetText(i18n.T("Готово", "Ready"))
		return
	}

	sData, exists := sp.sessions[sessionID]
	if !exists {
		sData = &SessionSFTPData{
			Client: client,
			HostID: hostID,
		}
		sp.sessions[sessionID] = sData
	} else {
		sData.Client = client
		sData.HostID = hostID
	}

	currentPath := sData.CurrentPath
	if currentPath == "" {
		currentPath = client.CurrentDir()
		sData.CurrentPath = currentPath
	}

	isTransferring := sData.Transfer.IsTransferring
	transferFraction := sData.Transfer.Fraction
	transferStatus := sData.Transfer.StatusText
	lastStatus := sData.LastStatus
	var cachedItems []sftp.FileItem
	hasCachedItems := sData.Items != nil
	if hasCachedItems {
		cachedItems = make([]sftp.FileItem, len(sData.Items))
		copy(cachedItems, sData.Items)
	}
	sp.sessMu.Unlock()

	sp.PathEntry.SetText(currentPath)

	if isTransferring {
		sp.ProgressBar.SetFraction(transferFraction)
		sp.StatusLabel.SetText(transferStatus)
		sp.CancelBtn.SetVisible(true)
	} else {
		sp.ProgressBar.SetFraction(0.0)
		sp.CancelBtn.SetVisible(false)
		if lastStatus != "" {
			sp.StatusLabel.SetText(lastStatus)
		} else if len(cachedItems) > 0 {
			sp.StatusLabel.SetText(i18n.Tf("Элементов: %d", "Items: %d", len(cachedItems)))
		} else {
			sp.StatusLabel.SetText(i18n.T("Готово", "Ready"))
		}
	}

	if hasCachedItems {
		sp.populateStore(cachedItems)
	} else {
		go sp.loadDirectoryInternal(sessionID, client, currentPath)
	}
}

// GetCurrentSessionID returns the currently displayed session ID
func (sp *SFTPPanel) GetCurrentSessionID() string {
	sp.sessMu.Lock()
	defer sp.sessMu.Unlock()
	return sp.currentSessID
}

// GetCurrentDir returns the directory path currently displayed in the SFTP panel
func (sp *SFTPPanel) GetCurrentDir() string {
	sp.sessMu.Lock()
	defer sp.sessMu.Unlock()
	return sp.currentDirLocked()
}

func (sp *SFTPPanel) currentDirLocked() string {
	if sData, ok := sp.sessions[sp.currentSessID]; ok && sData.CurrentPath != "" {
		return sData.CurrentPath
	}
	if sp.client != nil {
		return sp.client.CurrentDir()
	}
	return "/"
}

// RemoveSession cleans up state and cancels active transfers when a tab is closed
func (sp *SFTPPanel) RemoveSession(sessionID string) {
	sp.sessMu.Lock()
	if sData, ok := sp.sessions[sessionID]; ok {
		if sData.Transfer.CancelFunc != nil {
			sData.Transfer.CancelFunc()
		}
		delete(sp.sessions, sessionID)
	}
	wasCurrent := (sp.currentSessID == sessionID)
	if wasCurrent {
		sp.currentSessID = ""
		sp.client = nil
	}
	sp.sessMu.Unlock()

	if wasCurrent {
		glib.IdleAdd(func() {
			sp.TreeView.SetModel(nil)
			sp.ListStore.Clear()
			sp.TreeView.SetModel(sp.ListStore)
			sp.PathEntry.SetText("")
			sp.ProgressBar.SetFraction(0.0)
			sp.StatusLabel.SetText(i18n.T("Готово", "Ready"))
		})
	}
}

// InvalidateSessionCache invalidates cached file listing for a session (e.g. when cd in background)
func (sp *SFTPPanel) InvalidateSessionCache(sessionID string, newPath string) {
	sp.sessMu.Lock()
	defer sp.sessMu.Unlock()

	if sData, ok := sp.sessions[sessionID]; ok {
		sData.CurrentPath = newPath
		sData.Items = nil
	}
}

// LoadDirectory loads remote file list for currently active session
func (sp *SFTPPanel) LoadDirectory(path string) {
	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	client := sp.client
	sp.sessMu.Unlock()

	if client == nil || sessionID == "" {
		return
	}
	go sp.loadDirectoryInternal(sessionID, client, path)
}

func (sp *SFTPPanel) loadDirectoryInternal(sessionID string, client *sftp.Client, path string) {
	sp.sessMu.Lock()
	sData, ok := sp.sessions[sessionID]
	if !ok {
		sData = &SessionSFTPData{Client: client}
		sp.sessions[sessionID] = sData
	}
	if sData.IsLoading {
		sp.sessMu.Unlock()
		return
	}
	sData.IsLoading = true
	isCurrent := (sp.currentSessID == sessionID)
	sp.sessMu.Unlock()

	if isCurrent {
		glib.IdleAdd(func() {
			sp.sessMu.Lock()
			curr := (sp.currentSessID == sessionID)
			sp.sessMu.Unlock()
			if curr {
				sp.StatusLabel.SetText(i18n.T("Загрузка каталога...", "Loading directory..."))
			}
		})
	}

	items, err := client.ListDir(path)

	sp.sessMu.Lock()
	if sd, ok := sp.sessions[sessionID]; ok {
		sd.IsLoading = false
		if err == nil {
			sd.Items = items
			sd.CurrentPath = path
			client.SetCurrentDir(path)
		}
	}
	sp.sessMu.Unlock()

	glib.IdleAdd(func() {
		sp.sessMu.Lock()
		isStillCurrent := (sp.currentSessID == sessionID && sp.client == client)
		sp.sessMu.Unlock()

		if !isStillCurrent {
			return
		}

		if err != nil {
			sp.StatusLabel.SetText(i18n.T("Ошибка: ", "Error: ") + err.Error())
			log.Printf("[SFTP] Error loading directory %q: %v", path, err)
			return
		}

		sp.PathEntry.SetText(path)
		sp.populateStore(items)
		sp.StatusLabel.SetText(i18n.Tf("Элементов: %d", "Items: %d", len(items)))
	})
}

// UploadLocalFile uploads a single local file to the current remote directory with progress
func (sp *SFTPPanel) UploadLocalFile(localPath string) {
	if localPath == "" {
		return
	}
	sp.UploadLocalFiles([]string{localPath})
}

// UploadLocalFiles uploads one or more local files sequentially to the current remote directory with progress
func (sp *SFTPPanel) UploadLocalFiles(localPaths []string) {
	if len(localPaths) == 0 {
		return
	}

	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	client := sp.client
	sData := sp.sessions[sessionID]
	if client == nil || sessionID == "" || sData == nil {
		sp.sessMu.Unlock()
		return
	}
	if sData.Transfer.IsTransferring {
		sp.sessMu.Unlock()
		sp.showError(i18n.T("Передача уже выполняется", "Transfer already in progress"),
			i18n.T("Пожалуйста, дождитесь окончания текущей передачи файлов в этой сессии.", "Please wait for the current file transfer in this session to complete."))
		return
	}

	remoteDir := sp.currentDirLocked()
	totalFiles := len(localPaths)
	firstFileName := filepath.Base(localPaths[0])
	initialLabel := firstFileName
	if totalFiles > 1 {
		initialLabel = fmt.Sprintf("[1/%d] %s", totalFiles, firstFileName)
	}

	ctx, cancel := context.WithCancel(context.Background())
	sData.Transfer = SessionTransferState{
		IsTransferring: true,
		TransferType:   "upload",
		FileName:       initialLabel,
		Fraction:       0.0,
		StatusText:     i18n.T("Выгрузка: ", "Uploading: ") + initialLabel,
		CancelFunc:     cancel,
	}
	sp.sessMu.Unlock()

	sp.StatusLabel.SetText(i18n.T("Выгрузка: ", "Uploading: ") + initialLabel)
	sp.ProgressBar.SetFraction(0.0)
	sp.CancelBtn.SetVisible(true)

	pathsCopy := make([]string, len(localPaths))
	copy(pathsCopy, localPaths)

	go func() {
		uploadedCount := 0
		canceled := false
		var failedMsgs []string
		var singleErr error

		for idx, localPath := range pathsCopy {
			if ctx.Err() != nil {
				canceled = true
				break
			}

			fileName := filepath.Base(localPath)
			remoteDest := joinRemotePath(remoteDir, fileName)
			displayName := fileName
			if totalFiles > 1 {
				displayName = fmt.Sprintf("[%d/%d] %s", idx+1, totalFiles, fileName)
			}

			baseFraction := float64(idx) / float64(totalFiles)
			startStatus := i18n.T("Выгрузка: ", "Uploading: ") + displayName

			sp.sessMu.Lock()
			if sd, ok := sp.sessions[sessionID]; ok {
				sd.Transfer.FileName = displayName
				sd.Transfer.Fraction = baseFraction
				sd.Transfer.StatusText = startStatus
			}
			sp.sessMu.Unlock()

			if idx > 0 {
				fracSnap := baseFraction
				statusSnap := startStatus
				glib.IdleAdd(func() {
					sp.sessMu.Lock()
					isCurrent := (sp.currentSessID == sessionID)
					sp.sessMu.Unlock()
					if isCurrent {
						sp.ProgressBar.SetFraction(fracSnap)
						sp.StatusLabel.SetText(statusSnap)
					}
				})
			}

			err := client.UploadFile(ctx, localPath, remoteDest, func(transferred, total int64, speed float64) {
				if total <= 0 {
					return
				}
				fileFraction := float64(transferred) / float64(total)
				overallFraction := (float64(idx) + fileFraction) / float64(totalFiles)
				speedStr := formatFileSize(int64(speed)) + "/s"
				statusText := fmt.Sprintf("%s%s (%.0f%%, %s)",
					i18n.T("Выгрузка: ", "Uploading: "),
					displayName,
					fileFraction*100,
					speedStr,
				)

				sp.sessMu.Lock()
				if sd, ok := sp.sessions[sessionID]; ok {
					sd.Transfer.Fraction = overallFraction
					sd.Transfer.StatusText = statusText
				}
				sp.sessMu.Unlock()

				if atomic.CompareAndSwapInt32(&sData.Transfer.uiUpdatePending, 0, 1) {
					glib.IdleAdd(func() {
						atomic.StoreInt32(&sData.Transfer.uiUpdatePending, 0)
						sp.sessMu.Lock()
						isCurrent := (sp.currentSessID == sessionID)
						sp.sessMu.Unlock()
						if isCurrent {
							sp.ProgressBar.SetFraction(overallFraction)
							sp.StatusLabel.SetText(statusText)
						}
					})
				}
			})

			if err == nil {
				uploadedCount++
			} else if err == context.Canceled || ctx.Err() == context.Canceled {
				singleErr = context.Canceled
				canceled = true
				break
			} else {
				singleErr = err
				failedMsgs = append(failedMsgs, fmt.Sprintf("%s: %v", fileName, err))
			}
		}

		glib.IdleAdd(func() {
			var finalStatus string
			if totalFiles == 1 {
				if singleErr == nil {
					finalStatus = i18n.T("Выгрузка завершена: ", "Upload completed: ") + firstFileName
				} else if canceled {
					finalStatus = i18n.T("Выгрузка отменена: ", "Upload canceled: ") + firstFileName
				} else {
					finalStatus = i18n.T("Ошибка выгрузки: ", "Upload error: ") + singleErr.Error()
				}
			} else {
				if canceled {
					finalStatus = i18n.Tf("Выгрузка отменена (загружено %d из %d)", "Upload canceled (uploaded %d of %d)", uploadedCount, totalFiles)
				} else if len(failedMsgs) > 0 {
					finalStatus = i18n.Tf("Выгружено %d из %d (ошибок: %d)", "Uploaded %d of %d (errors: %d)", uploadedCount, totalFiles, len(failedMsgs))
				} else {
					finalStatus = i18n.Tf("Выгружено файлов: %d", "Uploaded files: %d", uploadedCount)
				}
			}

			sp.sessMu.Lock()
			if sd, ok := sp.sessions[sessionID]; ok {
				sd.Transfer.IsTransferring = false
				sd.Transfer.Fraction = 0.0
				sd.Transfer.StatusText = ""
				sd.Transfer.CancelFunc = nil
				sd.LastStatus = finalStatus
			}
			isCurrent := (sp.currentSessID == sessionID)
			sp.sessMu.Unlock()

			if isCurrent {
				sp.ProgressBar.SetFraction(0.0)
				sp.CancelBtn.SetVisible(false)
				sp.StatusLabel.SetText(finalStatus)
				if uploadedCount > 0 {
					sp.LoadDirectory(sp.GetCurrentDir())
				}
				if len(failedMsgs) > 0 {
					if totalFiles == 1 && singleErr != nil {
						sp.showError(i18n.T("Ошибка выгрузки файла", "Upload Error"),
							i18n.Tf("Не удалось выгрузить файл \"%s\":\n\n%s", "Failed to upload file \"%s\":\n\n%s", firstFileName, singleErr.Error()))
					} else {
						sp.showError(i18n.T("Ошибка выгрузки файлов", "Upload Errors"),
							i18n.Tf("Не удалось выгрузить некоторые файлы:\n\n%s", "Failed to upload some files:\n\n%s", strings.Join(failedMsgs, "\n")))
					}
				}
			} else if uploadedCount > 0 {
				go sp.loadDirectoryInternal(sessionID, client, sp.GetCurrentDir())
			}
		})
	}()
}

func (sp *SFTPPanel) showUploadFileChooser() {
	initialDir := sp.lastLocalDir
	if initialDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			initialDir = home
		}
	}

	PickFilesOutOfProcess(
		"open",
		i18n.T("Выберите файлы для выгрузки на сервер", "Select files to upload"),
		initialDir,
		"",
		true,
		func(paths []string) {
			if len(paths) > 0 {
				sp.lastLocalDir = filepath.Dir(paths[0])
				sp.UploadLocalFiles(paths)
			}
		},
	)
}

func (sp *SFTPPanel) downloadSelectedFile(iter *gtk.TreeIter) {
	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	client := sp.client
	sData := sp.sessions[sessionID]
	sp.sessMu.Unlock()

	if client == nil || sessionID == "" || sData == nil {
		return
	}
	if sData.Transfer.IsTransferring {
		sp.showError(i18n.T("Передача уже выполняется", "Transfer already in progress"),
			i18n.T("Пожалуйста, дождитесь окончания текущей передачи файлов в этой сессии.", "Please wait for the current file transfer in this session to complete."))
		return
	}

	valName, _ := sp.ListStore.GetValue(iter, SFTPColName)
	nameStr, _ := valName.GetString()
	valPath, _ := sp.ListStore.GetValue(iter, SFTPColPath)
	remotePath, _ := valPath.GetString()
	if remotePath == "" {
		remotePath = joinRemotePath(sp.GetCurrentDir(), nameStr)
	}

	initialDir := sp.lastLocalDir
	if initialDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			initialDir = home
		}
	}

	PickFilesOutOfProcess(
		"save",
		i18n.T("Сохранить файл на локальный компьютер", "Save file to local computer"),
		initialDir,
		nameStr,
		false,
		func(paths []string) {
			if len(paths) == 0 {
				return
			}
			localPath := paths[0]
			sp.lastLocalDir = filepath.Dir(localPath)

		ctx, cancel := context.WithCancel(context.Background())
		sp.sessMu.Lock()
		sData.Transfer = SessionTransferState{
			IsTransferring: true,
			TransferType:   "download",
			FileName:       nameStr,
			Fraction:       0.0,
			StatusText:     i18n.T("Скачивание: ", "Downloading: ") + nameStr,
			CancelFunc:     cancel,
		}
		sp.sessMu.Unlock()

		sp.StatusLabel.SetText(i18n.T("Скачивание: ", "Downloading: ") + nameStr)
		sp.ProgressBar.SetFraction(0.0)
		sp.CancelBtn.SetVisible(true)

		go func() {
			err := client.DownloadFile(ctx, remotePath, localPath, func(transferred, total int64, speed float64) {
				if total <= 0 {
					return
				}
				fraction := float64(transferred) / float64(total)
				speedStr := formatFileSize(int64(speed)) + "/s"
				statusText := fmt.Sprintf("%s %s (%.0f%%, %s)",
					i18n.T("Скачивание: ", "Downloading: "),
					nameStr,
					fraction*100,
					speedStr,
				)

				sp.sessMu.Lock()
				if sd, ok := sp.sessions[sessionID]; ok {
					sd.Transfer.Fraction = fraction
					sd.Transfer.StatusText = statusText
				}
				sp.sessMu.Unlock()

				if atomic.CompareAndSwapInt32(&sData.Transfer.uiUpdatePending, 0, 1) {
					glib.IdleAdd(func() {
						atomic.StoreInt32(&sData.Transfer.uiUpdatePending, 0)
						sp.sessMu.Lock()
						isCurrent := (sp.currentSessID == sessionID)
						sp.sessMu.Unlock()
						if isCurrent {
							sp.ProgressBar.SetFraction(fraction)
							sp.StatusLabel.SetText(statusText)
						}
					})
				}
			})

			glib.IdleAdd(func() {
				var finalStatus string
				if err == nil {
					finalStatus = i18n.T("Скачивание завершено: ", "Download completed: ") + nameStr
				} else if err == context.Canceled {
					finalStatus = i18n.T("Скачивание отменено: ", "Download canceled: ") + nameStr
				} else {
					finalStatus = i18n.T("Ошибка скачивания: ", "Download error: ") + err.Error()
				}

				sp.sessMu.Lock()
				if sd, ok := sp.sessions[sessionID]; ok {
					sd.Transfer.IsTransferring = false
					sd.Transfer.Fraction = 0.0
					sd.Transfer.StatusText = ""
					sd.Transfer.CancelFunc = nil
					sd.LastStatus = finalStatus
				}
				isCurrent := (sp.currentSessID == sessionID)
				sp.sessMu.Unlock()

				if isCurrent {
					sp.ProgressBar.SetFraction(0.0)
					sp.CancelBtn.SetVisible(false)
					sp.StatusLabel.SetText(finalStatus)
					if err != nil && err != context.Canceled {
						sp.showError(i18n.T("Ошибка загрузки файла", "Download Error"),
							i18n.Tf("Не удалось скачать файл \"%s\":\n\n%s", "Failed to download file \"%s\":\n\n%s", nameStr, err.Error()))
					}
				}
			})
		}()
	})
}

func (sp *SFTPPanel) showCreateFolderDialog() {
	if sp.client == nil {
		return
	}

	dlg, _ := gtk.DialogNew()
	dlg.SetTitle(i18n.T("Создать папку на сервере", "Create Folder on Server"))
	dlg.SetModal(true)
	dlg.SetDefaultSize(320, 120)

	contentArea, _ := dlg.GetContentArea()
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	vbox.SetMarginStart(12)
	vbox.SetMarginEnd(12)
	vbox.SetMarginTop(12)
	vbox.SetMarginBottom(12)

	lbl, _ := gtk.LabelNew(i18n.T("Имя новой папки:", "New folder name:"))
	lbl.SetHAlign(gtk.ALIGN_START)
	vbox.PackStart(lbl, false, false, 0)

	entry, _ := gtk.EntryNew()
	entry.SetActivatesDefault(true)
	vbox.PackStart(entry, false, false, 0)
	contentArea.Add(vbox)

	_, _ = dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	btnOk, _ := dlg.AddButton(i18n.T("Создать", "Create"), gtk.RESPONSE_OK)
	btnOk.SetCanDefault(true)
	dlg.SetDefault(btnOk)

	dlg.ShowAll()
	dlg.Present()

	if dlg.Run() == gtk.RESPONSE_OK {
		folderName, _ := entry.GetText()
		if folderName != "" {
			currDir := sp.GetCurrentDir()
			newPath := joinRemotePath(currDir, folderName)
			go func() {
				err := sp.client.Mkdir(newPath)
				glib.IdleAdd(func() {
					if err == nil {
						sp.LoadDirectory(currDir)
					} else {
						sp.StatusLabel.SetText(i18n.T("Ошибка создания папки: ", "Folder creation error: ") + err.Error())
						sp.showError(i18n.T("Ошибка создания папки", "Folder Creation Error"),
							i18n.Tf("Не удалось создать папку \"%s\":\n\n%s", "Failed to create folder \"%s\":\n\n%s", folderName, err.Error()))
					}
				})
			}()
		}
	}
	dlg.Destroy()
}

func (sp *SFTPPanel) showRenameDialog(oldName, oldPath string) {
	if sp.client == nil {
		return
	}

	if oldPath == "" {
		oldPath = joinRemotePath(sp.GetCurrentDir(), oldName)
	}

	dlg, _ := gtk.DialogNew()
	dlg.SetTitle(i18n.T("Переименовать файл / папку", "Rename File / Folder"))
	dlg.SetModal(true)
	dlg.SetDefaultSize(320, 120)

	contentArea, _ := dlg.GetContentArea()
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	vbox.SetMarginStart(12)
	vbox.SetMarginEnd(12)
	vbox.SetMarginTop(12)
	vbox.SetMarginBottom(12)

	lbl, _ := gtk.LabelNew(i18n.T("Новое имя:", "New name:"))
	lbl.SetHAlign(gtk.ALIGN_START)
	vbox.PackStart(lbl, false, false, 0)

	entry, _ := gtk.EntryNew()
	entry.SetText(oldName)
	entry.SetActivatesDefault(true)
	vbox.PackStart(entry, false, false, 0)
	contentArea.Add(vbox)

	_, _ = dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	btnOk, _ := dlg.AddButton(i18n.T("Сохранить", "Save"), gtk.RESPONSE_OK)
	btnOk.SetCanDefault(true)
	dlg.SetDefault(btnOk)

	dlg.ShowAll()
	dlg.Present()

	if dlg.Run() == gtk.RESPONSE_OK {
		newName, _ := entry.GetText()
		if newName != "" && newName != oldName {
			currDir := parentOf(oldPath)
			newPath := joinRemotePath(currDir, newName)
			viewDir := sp.GetCurrentDir()
			go func() {
				err := sp.client.Rename(oldPath, newPath)
				glib.IdleAdd(func() {
					if err == nil {
						sp.LoadDirectory(viewDir)
					} else {
						sp.StatusLabel.SetText(i18n.T("Ошибка переименования: ", "Rename error: ") + err.Error())
						sp.showError(i18n.T("Ошибка переименования", "Rename Error"),
							i18n.Tf("Не удалось переименовать \"%s\" в \"%s\":\n\n%s", "Failed to rename \"%s\" to \"%s\":\n\n%s", oldName, newName, err.Error()))
					}
				})
			}()
		}
	}
	dlg.Destroy()
}

func (sp *SFTPPanel) triggerRemoteEdit(remotePath string) {
	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	hostID := sp.currentHostID
	client := sp.client
	editorPref := sp.editorPref
	sp.sessMu.Unlock()

	if client == nil || sp.watcherMgr == nil || sessionID == "" {
		return
	}

	sp.StatusLabel.SetText(i18n.T("Открытие в редакторе...", "Opening in editor..."))
	downloadFn := func(localPath string) error {
		return client.DownloadFile(context.Background(), remotePath, localPath, nil)
	}

	uploadFn := func(ctx context.Context, localPath, remPath string) error {
		glib.IdleAdd(func() {
			sp.sessMu.Lock()
			isCurrent := (sp.currentSessID == sessionID)
			sp.sessMu.Unlock()
			if isCurrent {
				sp.StatusLabel.SetText(i18n.T("Сохранение на сервер: ", "Saving to server: ") + remoteBaseName(remPath))
			}
		})
		err := client.UploadFile(ctx, localPath, remPath, nil)
		glib.IdleAdd(func() {
			sp.sessMu.Lock()
			isCurrent := (sp.currentSessID == sessionID)
			sp.sessMu.Unlock()
			if isCurrent {
				if err == nil {
					sp.StatusLabel.SetText(i18n.T("Файл сохранен: ", "File saved: ") + remoteBaseName(remPath))
				} else {
					sp.StatusLabel.SetText(i18n.T("Ошибка сохранения: ", "Save error: ") + err.Error())
				}
			}
		})
		return err
	}

	go func() {
		err := sp.watcherMgr.OpenForEditing(hostID, remotePath, downloadFn, uploadFn, editorPref)
		glib.IdleAdd(func() {
			sp.sessMu.Lock()
			isCurrent := (sp.currentSessID == sessionID)
			sp.sessMu.Unlock()
			if isCurrent {
				if err != nil {
					sp.StatusLabel.SetText(i18n.T("Ошибка открытия: ", "Open error: ") + err.Error())
					sp.showError(i18n.T("Ошибка открытия файла", "File Open Error"),
						i18n.Tf("Не удалось открыть файл \"%s\":\n\n%s", "Failed to open file \"%s\":\n\n%s", remoteBaseName(remotePath), err.Error()))
				} else {
					sp.StatusLabel.SetText(i18n.T("Файл открыт в редакторе", "File opened in editor"))
				}
			}
		})
	}()
}

type sftpSelectedFile struct {
	name  string
	isDir bool
	path  string
	iter  *gtk.TreeIter
}

func (sp *SFTPPanel) getSelectedFiles() []sftpSelectedFile {
	sel, err := sp.TreeView.GetSelection()
	if err != nil {
		return nil
	}
	var files []sftpSelectedFile
	sel.SelectedForEach(func(model *gtk.TreeModel, path *gtk.TreePath, iter *gtk.TreeIter) {
		valName, _ := sp.ListStore.GetValue(iter, SFTPColName)
		nameStr, _ := valName.GetString()
		valIsDir, _ := sp.ListStore.GetValue(iter, SFTPColIsDir)
		isDirVal, _ := valIsDir.GoValue()
		isDir, _ := isDirVal.(bool)
		valPath, _ := sp.ListStore.GetValue(iter, SFTPColPath)
		pStr, _ := valPath.GetString()
		if pStr == "" && nameStr != "" {
			pStr = joinRemotePath(sp.GetCurrentDir(), nameStr)
		}
		if nameStr != "" {
			files = append(files, sftpSelectedFile{
				name:  nameStr,
				isDir: isDir,
				path:  pStr,
				iter:  iter,
			})
		}
	})
	return files
}

func (sp *SFTPPanel) renameSelectedFile() {
	files := sp.getSelectedFiles()
	if len(files) != 1 {
		return
	}
	sp.showRenameDialog(files[0].name, files[0].path)
}

func (sp *SFTPPanel) deleteSelectedFiles() {
	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	client := sp.client
	sp.sessMu.Unlock()

	if client == nil || sessionID == "" {
		return
	}
	files := sp.getSelectedFiles()
	if len(files) == 0 {
		return
	}

	var confirmMsg string
	if len(files) == 1 {
		confirmMsg = i18n.Tf("Вы уверены, что хотите удалить '%s'?", "Are you sure you want to delete '%s'?", files[0].name)
	} else {
		confirmMsg = i18n.Tf("Вы уверены, что хотите удалить выбранные элементы (%d шт.)?", "Are you sure you want to delete selected items (%d)?", len(files))
	}

	dlg := gtk.MessageDialogNew(nil, gtk.DIALOG_MODAL, gtk.MESSAGE_QUESTION, gtk.BUTTONS_YES_NO, "%s", confirmMsg)
	if dlg.Run() == gtk.RESPONSE_YES {
		dlg.Destroy()
		sp.StatusLabel.SetText(i18n.T("Удаление...", "Deleting..."))
		go func() {
			var errCount int
			for _, f := range files {
				if err := client.Remove(f.path); err != nil {
					errCount++
				}
			}
			glib.IdleAdd(func() {
				sp.sessMu.Lock()
				isCurrent := (sp.currentSessID == sessionID)
				sp.sessMu.Unlock()

				if isCurrent {
					if errCount > 0 {
						sp.StatusLabel.SetText(i18n.Tf("Ошибок при удалении: %d", "Errors while deleting: %d", errCount))
						sp.showError(i18n.T("Ошибка удаления", "Deletion Error"),
							i18n.Tf("При удалении элементов произошло ошибок: %d", "Errors while deleting items: %d", errCount))
					} else {
						sp.StatusLabel.SetText(i18n.T("Удаление завершено", "Deletion completed"))
					}
					sp.LoadDirectory(sp.GetCurrentDir())
				} else {
					go sp.loadDirectoryInternal(sessionID, client, sp.GetCurrentDir())
				}
			})
		}()
	} else {
		dlg.Destroy()
	}
}

func (sp *SFTPPanel) downloadMultipleFiles(files []sftpSelectedFile) {
	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	client := sp.client
	sData := sp.sessions[sessionID]
	sp.sessMu.Unlock()

	if client == nil || len(files) == 0 || sessionID == "" || sData == nil {
		return
	}
	if sData.Transfer.IsTransferring {
		sp.showError(i18n.T("Передача уже выполняется", "Transfer already in progress"),
			i18n.T("Пожалуйста, дождитесь окончания текущей передачи файлов в этой сессии.", "Please wait for the current file transfer in this session to complete."))
		return
	}

	initialDir := sp.lastLocalDir
	if initialDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			initialDir = home
		}
	}

	PickFilesOutOfProcess(
		"folder",
		i18n.T("Выберите папку для сохранения файлов", "Select destination folder to save files"),
		initialDir,
		"",
		false,
		func(paths []string) {
			if len(paths) == 0 {
				return
			}
			targetDir := paths[0]
			sp.lastLocalDir = targetDir

			ctx, cancel := context.WithCancel(context.Background())
			sp.sessMu.Lock()
			sData.Transfer = SessionTransferState{
				IsTransferring: true,
				TransferType:   "download_multi",
				FileName:       fmt.Sprintf("%d files", len(files)),
				Fraction:       0.0,
				StatusText:     i18n.T("Скачивание файлов...", "Downloading files..."),
				CancelFunc:     cancel,
			}
			sp.sessMu.Unlock()

		sp.StatusLabel.SetText(i18n.T("Скачивание файлов...", "Downloading files..."))
		sp.ProgressBar.SetFraction(0.0)
		sp.CancelBtn.SetVisible(true)

		go func() {
			var nonDirFiles []sftpSelectedFile
			for _, f := range files {
				if !f.isDir {
					nonDirFiles = append(nonDirFiles, f)
				}
			}
			totalCount := len(nonDirFiles)
			for i, f := range nonDirFiles {
				if ctx.Err() != nil {
					break
				}
				cleanName := filepath.Base(f.name)
				localDest := filepath.Join(targetDir, cleanName)
				statusText := fmt.Sprintf("%s (%d/%d): %s",
					i18n.T("Скачивание: ", "Downloading: "),
					i+1, totalCount, cleanName)

				sp.sessMu.Lock()
				if sd, ok := sp.sessions[sessionID]; ok {
					sd.Transfer.Fraction = float64(i) / float64(totalCount)
					sd.Transfer.StatusText = statusText
				}
				sp.sessMu.Unlock()

				glib.IdleAdd(func() {
					sp.sessMu.Lock()
					isCurrent := (sp.currentSessID == sessionID)
					sp.sessMu.Unlock()
					if isCurrent {
						sp.ProgressBar.SetFraction(float64(i) / float64(totalCount))
						sp.StatusLabel.SetText(statusText)
					}
				})

				_ = client.DownloadFile(ctx, f.path, localDest, nil)
			}

			glib.IdleAdd(func() {
				finalStatus := i18n.T("Скачивание завершено", "Download completed")
				if ctx.Err() != nil {
					finalStatus = i18n.T("Скачивание отменено", "Download canceled")
				}
				sp.sessMu.Lock()
				if sd, ok := sp.sessions[sessionID]; ok {
					sd.Transfer.IsTransferring = false
					sd.Transfer.Fraction = 0.0
					sd.Transfer.StatusText = ""
					sd.Transfer.CancelFunc = nil
					sd.LastStatus = finalStatus
				}
				isCurrent := (sp.currentSessID == sessionID)
				sp.sessMu.Unlock()

				if isCurrent {
					sp.ProgressBar.SetFraction(0.0)
					sp.CancelBtn.SetVisible(false)
					sp.StatusLabel.SetText(finalStatus)
				}
			})
		}()
	})
}

func (sp *SFTPPanel) showContextMenu(iter *gtk.TreeIter, eventTime uint32) {
	selectedFiles := sp.getSelectedFiles()
	if len(selectedFiles) > 1 {
		menu, _ := gtk.MenuNew()

		mDownload, _ := gtk.MenuItemNewWithLabel(i18n.Tf("Скачать выбранные файлы (%d)...", "Download selected files (%d)...", len(selectedFiles)))
		mDownload.Connect("activate", func() {
			sp.downloadMultipleFiles(selectedFiles)
		})
		menu.Append(mDownload)

		mDelete, _ := gtk.MenuItemNewWithLabel(i18n.Tf("Удалить выбранные элементы (%d шт.) (Delete)", "Delete selected items (%d) (Delete)", len(selectedFiles)))
		mDelete.Connect("activate", func() {
			sp.deleteSelectedFiles()
		})
		menu.Append(mDelete)

		sep, _ := gtk.SeparatorMenuItemNew()
		menu.Append(sep)

		mUpload, _ := gtk.MenuItemNewWithLabel(i18n.T("Выгрузить файл на сервер (Upload)...", "Upload file to server..."))
		mUpload.Connect("activate", func() {
			sp.showUploadFileChooser()
		})
		menu.Append(mUpload)

		mMkdir, _ := gtk.MenuItemNewWithLabel(i18n.T("Создать новую папку (F7)...", "Create new folder (F7)..."))
		mMkdir.Connect("activate", func() {
			sp.showCreateFolderDialog()
		})
		menu.Append(mMkdir)

		mRefresh, _ := gtk.MenuItemNewWithLabel(i18n.T("Обновить каталог (F5)", "Refresh directory (F5)"))
		mRefresh.Connect("activate", func() {
			sp.LoadDirectory(sp.GetCurrentDir())
		})
		menu.Append(mRefresh)

		menu.ShowAll()
		menu.PopupAtPointer(nil)
		return
	}

	valName, _ := sp.ListStore.GetValue(iter, SFTPColName)
	nameStr, _ := valName.GetString()
	valIsDir, _ := sp.ListStore.GetValue(iter, SFTPColIsDir)
	isDirVal, _ := valIsDir.GoValue()
	isDir, _ := isDirVal.(bool)

	valPath, _ := sp.ListStore.GetValue(iter, SFTPColPath)
	remotePath, _ := valPath.GetString()
	if remotePath == "" {
		remotePath = joinRemotePath(sp.GetCurrentDir(), nameStr)
	}

	menu, _ := gtk.MenuNew()

	if !isDir {
		mEdit, _ := gtk.MenuItemNewWithLabel(i18n.T("Открыть во внешнем редакторе", "Open in external editor"))
		mEdit.Connect("activate", func() {
			sp.triggerRemoteEdit(remotePath)
		})
		menu.Append(mEdit)

		mDownload, _ := gtk.MenuItemNewWithLabel(i18n.T("Скачать файл (Download)", "Download file"))
		mDownload.Connect("activate", func() {
			sp.downloadSelectedFile(iter)
		})
		menu.Append(mDownload)
	}

	mRename, _ := gtk.MenuItemNewWithLabel(i18n.T("Переименовать (F2)", "Rename (F2)"))
	mRename.Connect("activate", func() {
		sp.showRenameDialog(nameStr, remotePath)
	})
	menu.Append(mRename)

	mDelete, _ := gtk.MenuItemNewWithLabel(i18n.T("Удалить (Delete)", "Delete (Delete)"))
	mDelete.Connect("activate", func() {
		sp.deleteSelectedFiles()
	})
	menu.Append(mDelete)

	sep, _ := gtk.SeparatorMenuItemNew()
	menu.Append(sep)

	mUpload, _ := gtk.MenuItemNewWithLabel(i18n.T("Выгрузить файл на сервер (Upload)...", "Upload file to server..."))
	mUpload.Connect("activate", func() {
		sp.showUploadFileChooser()
	})
	menu.Append(mUpload)

	mMkdir, _ := gtk.MenuItemNewWithLabel(i18n.T("Создать новую папку (F7)...", "Create new folder (F7)..."))
	mMkdir.Connect("activate", func() {
		sp.showCreateFolderDialog()
	})
	menu.Append(mMkdir)

	mRefresh, _ := gtk.MenuItemNewWithLabel(i18n.T("Обновить каталог (F5)", "Refresh directory (F5)"))
	mRefresh.Connect("activate", func() {
		sp.LoadDirectory(sp.GetCurrentDir())
	})
	menu.Append(mRefresh)

	menu.ShowAll()
	menu.PopupAtPointer(nil)
}

func (sp *SFTPPanel) showEmptyAreaContextMenu(eventTime uint32) {
	menu, _ := gtk.MenuNew()

	mUpload, _ := gtk.MenuItemNewWithLabel(i18n.T("Выгрузить файл на сервер (Upload)...", "Upload file to server..."))
	mUpload.Connect("activate", func() {
		sp.showUploadFileChooser()
	})
	menu.Append(mUpload)

	mMkdir, _ := gtk.MenuItemNewWithLabel(i18n.T("Создать новую папку (F7)...", "Create new folder (F7)..."))
	mMkdir.Connect("activate", func() {
		sp.showCreateFolderDialog()
	})
	menu.Append(mMkdir)

	mRefresh, _ := gtk.MenuItemNewWithLabel(i18n.T("Обновить каталог (F5)", "Refresh directory (F5)"))
	mRefresh.Connect("activate", func() {
		sp.LoadDirectory(sp.GetCurrentDir())
	})
	menu.Append(mRefresh)

	menu.ShowAll()
	menu.PopupAtPointer(nil)
}

func formatFileSize(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	} else if size < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(size)/1024)
	} else if size < 1024*1024*1024 {
		return fmt.Sprintf("%.1f MB", float64(size)/(1024*1024))
	}
	return fmt.Sprintf("%.1f GB", float64(size)/(1024*1024*1024))
}

func (sp *SFTPPanel) showError(title, msg string) {
	dlg := gtk.MessageDialogNew(nil, gtk.DIALOG_DESTROY_WITH_PARENT, gtk.MESSAGE_ERROR, gtk.BUTTONS_OK, "%s", msg)
	dlg.SetTitle(title)
	dlg.Connect("response", func(_ *gtk.Dialog, _ gtk.ResponseType) {
		dlg.Destroy()
	})
	dlg.ShowAll()
}

// UpdateTheme updates SFTP button icons based on dark/light mode
func (p *SFTPPanel) UpdateTheme(isDark bool) {
	if p == nil {
		return
	}
	if p.UploadBtn != nil {
		p.UploadBtn.SetImage(GetUploadImage(isDark))
		p.UploadBtn.ShowAll()
	}
	if p.DownloadBtn != nil {
		p.DownloadBtn.SetImage(GetDownloadImage(isDark))
		p.DownloadBtn.ShowAll()
	}
}

// CancelActiveTransfer cancels any ongoing file transfer for the active session.
func (sp *SFTPPanel) CancelActiveTransfer() {
	sp.sessMu.Lock()
	sessionID := sp.currentSessID
	sData := sp.sessions[sessionID]
	var cancelFn context.CancelFunc
	if sData != nil && sData.Transfer.IsTransferring {
		cancelFn = sData.Transfer.CancelFunc
	}
	sp.sessMu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
}

func normalizeRemotePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return p
}

func joinRemotePath(base, elem string) string {
	base = normalizeRemotePath(strings.TrimSpace(base))
	elem = strings.Trim(strings.ReplaceAll(elem, "\\", "/"), "/")
	if base == "" {
		return elem
	}
	if elem == "" {
		return base
	}
	if strings.HasSuffix(base, "/") {
		return base + elem
	}
	return base + "/" + elem
}

func parentOf(dir string) string {
	dir = normalizeRemotePath(strings.TrimSpace(dir))
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" || dir == "/" {
		return "/"
	}
	// Check Windows drive root like "C:"
	if len(dir) == 2 && dir[1] == ':' {
		return dir + "/"
	}
	idx := strings.LastIndex(dir, "/")
	if idx == -1 {
		return "/"
	}
	if idx == 0 {
		return "/"
	}
	parent := dir[:idx]
	if len(parent) == 2 && parent[1] == ':' {
		return parent + "/"
	}
	return parent
}

func remoteBaseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimRight(p, "/")
	idx := strings.LastIndex(p, "/")
	if idx != -1 {
		return p[idx+1:]
	}
	return p
}

