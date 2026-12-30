package ui

import (
	"os"
	"strings"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/mcp"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/gtk"
)

// ShowMCPGrantDialog opens a non-blocking dialog to create, inspect, copy, or revoke
// an MCP access grant for a specific SSH host or folder.
func (app *AppWindow) ShowMCPGrantDialog(targetType, targetID, targetName string) {
	if app.store == nil || targetID == "" {
		return
	}

	existing, _ := mcp.FindGrantForTarget(app.store, targetType, targetID)
	grant := mcp.Grant{
		TargetType:        targetType,
		TargetID:          targetID,
		TargetName:        targetName,
		UploadMode:        mcp.UploadModeDeny,
		CommandTimeoutSec: 30,
	}
	isActive := false
	if existing != nil {
		grant = *existing
		isActive = true
	}

	dlg, err := gtk.DialogNew()
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.Tf("🤖 MCP-доступ для AI-агента: %s", "🤖 MCP Access for AI Agent: %s", targetName))
	dlg.SetTransientFor(app.Window)
	dlg.SetDefaultSize(560, 420)
	dlg.AddButton(i18n.T("Закрыть", "Close"), gtk.RESPONSE_CLOSE)

	contentArea, _ := dlg.GetContentArea()
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 8)
	vbox.SetMarginTop(12)
	vbox.SetMarginBottom(12)
	vbox.SetMarginStart(12)
	vbox.SetMarginEnd(12)

	warnLbl, _ := gtk.LabelNew(i18n.T(
		"Грант позволяет AI-агенту (Antigravity, Claude Code, Codex) подключаться по SSH к выбранному хосту/папке через локальный MCP (pac --mcp), даже когда окно PAC закрыто.",
		"A grant lets an AI agent (Antigravity, Claude Code, Codex) connect over SSH to this host/folder via local MCP (pac --mcp), even while PAC is closed.",
	))
	warnLbl.SetXAlign(0)
	warnLbl.SetLineWrap(true)
	vbox.PackStart(warnLbl, false, false, 0)

	grid, _ := gtk.GridNew()
	grid.SetRowSpacing(6)
	grid.SetColumnSpacing(8)

	// Read-only checkbox
	chkReadOnly, _ := gtk.CheckButtonNewWithLabel(i18n.T("Только чтение (запретить ssh_exec и sftp_upload, разрешить только server_info/sftp_list/sftp_read)", "Read-only (block ssh_exec and sftp_upload, allow only server_info/sftp_list/sftp_read)"))
	chkReadOnly.SetActive(grant.ReadOnly)
	grid.Attach(chkReadOnly, 0, 0, 2, 1)

	// SFTP upload policy
	lblUpload, _ := gtk.LabelNew(i18n.T("Выгрузка SFTP:", "SFTP Upload:"))
	lblUpload.SetHAlign(gtk.ALIGN_END)
	comboUpload, _ := gtk.ComboBoxTextNew()
	comboUpload.Append(mcp.UploadModeDeny, i18n.T("Запрещена (безопасно)", "Blocked (safe default)"))
	comboUpload.Append(mcp.UploadModeFolder, i18n.T("Только из указанной локальной папки", "Allowed from specific local folder only"))
	comboUpload.SetActiveID(grant.UploadMode)
	grid.Attach(lblUpload, 0, 1, 1, 1)
	grid.Attach(comboUpload, 1, 1, 1, 1)

	// Upload folder path
	lblDir, _ := gtk.LabelNew(i18n.T("Папка выгрузки:", "Upload Folder:"))
	lblDir.SetHAlign(gtk.ALIGN_END)
	entryDir, _ := gtk.EntryNew()
	entryDir.SetPlaceholderText("/path/to/build/artifacts")
	entryDir.SetText(grant.UploadDir)
	entryDir.SetHExpand(true)
	entryDir.SetSensitive(grant.UploadMode == mcp.UploadModeFolder)
	grid.Attach(lblDir, 0, 2, 1, 1)
	grid.Attach(entryDir, 1, 2, 1, 1)

	// Command timeout
	lblTimeout, _ := gtk.LabelNew(i18n.T("Таймаут команд (сек):", "Command timeout (sec):"))
	lblTimeout.SetHAlign(gtk.ALIGN_END)
	spinTimeout, _ := gtk.SpinButtonNewWithRange(5, 300, 5)
	spinTimeout.SetValue(float64(grant.CommandTimeoutSec))
	grid.Attach(lblTimeout, 0, 3, 1, 1)
	grid.Attach(spinTimeout, 1, 3, 1, 1)

	vbox.PackStart(grid, false, false, 0)

	comboUpload.Connect("changed", func() {
		entryDir.SetSensitive(comboUpload.GetActiveID() == mcp.UploadModeFolder)
	})

	// JSON config preview
	lblCfg, _ := gtk.LabelNew(i18n.T("Конфигурация MCP для клиента (JSON):", "MCP Client Configuration (JSON):"))
	lblCfg.SetXAlign(0)
	vbox.PackStart(lblCfg, false, false, 0)

	textView, _ := gtk.TextViewNew()
	textView.SetEditable(false)
	textView.SetMonospace(true)
	buf, _ := textView.GetBuffer()
	scrolled, _ := gtk.ScrolledWindowNew(nil, nil)
	scrolled.SetPolicy(gtk.POLICY_AUTOMATIC, gtk.POLICY_AUTOMATIC)
	scrolled.SetShadowType(gtk.SHADOW_IN)
	scrolled.SetVExpand(true)
	scrolled.Add(textView)
	vbox.PackStart(scrolled, true, true, 0)

	exePath, _ := os.Executable()
	if exePath == "" {
		exePath = "pac"
	}

	// Action buttons
	btnBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 6)
	btnSave, _ := gtk.ButtonNewWithLabel(i18n.T("Выдать / Сохранить грант", "Grant / Save Access"))
	btnCopy, _ := gtk.ButtonNewWithLabel(i18n.T("Копировать JSON", "Copy JSON"))
	btnRevoke, _ := gtk.ButtonNewWithLabel(i18n.T("Отозвать доступ", "Revoke Access"))
	btnBox.PackStart(btnSave, false, false, 0)
	btnBox.PackStart(btnCopy, false, false, 0)
	btnBox.PackEnd(btnRevoke, false, false, 0)
	vbox.PackStart(btnBox, false, false, 0)

	refreshView := func() {
		if isActive {
			buf.SetText(mcp.BuildClientConfigSnippet(exePath, grant))
			btnCopy.SetSensitive(true)
			btnRevoke.SetSensitive(true)
		} else {
			buf.SetText(i18n.T("Доступ не выдан. Нажмите «Выдать / Сохранить грант» для создания токена.", "No active grant. Click 'Grant / Save Access' to create one."))
			btnCopy.SetSensitive(false)
			btnRevoke.SetSensitive(false)
		}
	}
	refreshView()

	btnSave.Connect("clicked", func() {
		if grant.ID == "" {
			grant.ID = mcp.NewGrantID()
		}
		grant.ReadOnly = chkReadOnly.GetActive()
		grant.UploadMode = comboUpload.GetActiveID()
		dirTxt, _ := entryDir.GetText()
		grant.UploadDir = strings.TrimSpace(dirTxt)
		grant.CommandTimeoutSec = int(spinTimeout.GetValue())
		if err := mcp.UpsertGrant(app.store, grant); err != nil {
			app.ShowError(i18n.T("Ошибка MCP", "MCP Error"), err.Error())
			return
		}
		isActive = true
		refreshView()
		app.SetStatus(i18n.Tf("🤖 MCP-грант активен для %s", "🤖 MCP grant active for %s", targetName))
	})

	btnCopy.Connect("clicked", func() {
		if cb, err := gtk.ClipboardGet(gdk.SELECTION_CLIPBOARD); err == nil {
			cb.SetText(mcp.BuildClientConfigSnippet(exePath, grant))
			app.SetStatus(i18n.T("JSON-конфиг MCP скопирован в буфер обмена", "MCP JSON config copied to clipboard"))
		}
	})

	btnRevoke.Connect("clicked", func() {
		if grant.ID != "" {
			_ = mcp.RevokeGrant(app.store, grant.ID)
		}
		grant.ID = ""
		isActive = false
		refreshView()
		app.SetStatus(i18n.Tf("🤖 MCP-доступ отозван для %s", "🤖 MCP access revoked for %s", targetName))
	})

	contentArea.PackStart(vbox, true, true, 0)
	dlg.Connect("response", func(_ *gtk.Dialog, _ gtk.ResponseType) {
		dlg.Destroy()
	})
	dlg.ShowAll()
}

// Keep storage import referenced cleanly.
var _ = storage.ProtoSSH
