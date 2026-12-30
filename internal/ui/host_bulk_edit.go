package ui

import (
	"fmt"
	"strings"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/gtk"
)

// BulkHostPatch describes optional fields to apply across multiple selected hosts.
type BulkHostPatch struct {
	ApplyGroup       bool
	GroupID          string
	ApplyTags        bool
	TagsMode         string // "add" or "replace"
	Tags             string
	ApplyUsername    bool
	Username         string
	ApplyKeyPath     bool
	KeyPath          string
	ApplyJumpHost    bool
	ProxyJumpHost    string
	ApplyKeepAlive   bool
	KeepAliveSec     int
	ApplyAutoSFTP    bool
	AutoSFTP         bool
	ApplyColorScheme bool
	ColorScheme      string
}

// ApplyBulkPatch mutates h according to the enabled fields in patch.
func ApplyBulkPatch(h *storage.Host, patch BulkHostPatch) {
	if h == nil {
		return
	}
	if patch.ApplyGroup {
		h.GroupID = patch.GroupID
	}
	if patch.ApplyTags {
		if patch.TagsMode == "replace" {
			h.Tags = strings.TrimSpace(patch.Tags)
		} else {
			existing := ParseHostTags(h.Tags)
			added := ParseHostTags(patch.Tags)
			seen := make(map[string]bool, len(existing)+len(added))
			var merged []string
			for _, t := range existing {
				if !seen[t] {
					seen[t] = true
					merged = append(merged, t)
				}
			}
			for _, t := range added {
				if !seen[t] {
					seen[t] = true
					merged = append(merged, t)
				}
			}
			h.Tags = strings.Join(merged, ", ")
		}
	}
	if patch.ApplyUsername {
		h.Username = strings.TrimSpace(patch.Username)
	}
	if patch.ApplyKeyPath {
		h.KeyPath = strings.TrimSpace(patch.KeyPath)
	}
	if patch.ApplyJumpHost {
		h.ProxyJumpHost = patch.ProxyJumpHost
	}
	if patch.ApplyKeepAlive {
		h.SSHKeepAliveInterval = patch.KeepAliveSec
	}
	if patch.ApplyAutoSFTP {
		h.AutoSFTP = patch.AutoSFTP
	}
	if patch.ApplyColorScheme {
		h.ColorScheme = patch.ColorScheme
	}
}

// ShowBulkEditHostsDialog opens a non-blocking dialog to update selected fields across multiple hosts.
func ShowBulkEditHostsDialog(parent *gtk.Window, store *storage.Store, hostIDs []string, onSaved func()) {
	if store == nil || len(hostIDs) == 0 {
		return
	}

	dlg, err := gtk.DialogNew()
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.Tf("Массовое редактирование (%d хостов)", "Bulk Edit (%d hosts)", len(hostIDs)))
	if parent != nil {
		dlg.SetTransientFor(parent)
	}
	dlg.SetDefaultSize(480, 400)
	dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	dlg.AddButton(i18n.T("Применить", "Apply"), gtk.RESPONSE_OK)

	contentArea, _ := dlg.GetContentArea()
	grid, _ := gtk.GridNew()
	grid.SetRowSpacing(8)
	grid.SetColumnSpacing(8)
	grid.SetMarginTop(12)
	grid.SetMarginBottom(12)
	grid.SetMarginStart(12)
	grid.SetMarginEnd(12)

	hint, _ := gtk.LabelNew(i18n.T(
		"Отметьте галочками только те поля, которые нужно изменить у всех выбранных хостов:",
		"Check only the fields you want to update across all selected hosts:",
	))
	hint.SetXAlign(0)
	hint.SetLineWrap(true)
	grid.Attach(hint, 0, 0, 2, 1)

	row := 1
	addCheckRow := func(label string, widget gtk.IWidget) *gtk.CheckButton {
		chk, _ := gtk.CheckButtonNewWithLabel(label)
		widget.ToWidget().SetSensitive(false)
		widget.ToWidget().SetHExpand(true)
		chk.Connect("toggled", func() {
			widget.ToWidget().SetSensitive(chk.GetActive())
		})
		grid.Attach(chk, 0, row, 1, 1)
		grid.Attach(widget, 1, row, 1, 1)
		row++
		return chk
	}

	// 1. Group
	groupCombo, _ := gtk.ComboBoxTextNew()
	groupCombo.Append("root", i18n.T("Все подключения (Корень)", "All Connections (Root)"))
	if groups, gErr := store.GetAllGroups(); gErr == nil {
		for _, g := range groups {
			if g.ID != "root" {
				groupCombo.Append(g.ID, g.Name)
			}
		}
	}
	groupCombo.SetActiveID("root")
	chkGroup := addCheckRow(i18n.T("Папка:", "Folder:"), groupCombo)

	// 2. Tags (mode + entry)
	tagsBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)
	tagsModeCombo, _ := gtk.ComboBoxTextNew()
	tagsModeCombo.Append("add", i18n.T("Добавить", "Add"))
	tagsModeCombo.Append("replace", i18n.T("Заменить", "Replace"))
	tagsModeCombo.SetActiveID("add")
	entryTags, _ := gtk.EntryNew()
	entryTags.SetPlaceholderText("prod, web")
	tagsBox.PackStart(tagsModeCombo, false, false, 0)
	tagsBox.PackStart(entryTags, true, true, 0)
	chkTags := addCheckRow(i18n.T("Теги:", "Tags:"), tagsBox)

	// 3. Username
	entryUser, _ := gtk.EntryNew()
	chkUser := addCheckRow(i18n.T("Логин:", "Username:"), entryUser)

	// 4. SSH Key Path
	entryKey, _ := gtk.EntryNew()
	entryKey.SetPlaceholderText("~/.ssh/id_ed25519")
	chkKey := addCheckRow(i18n.T("SSH-ключ:", "SSH Key:"), entryKey)

	// 5. ProxyJump
	jumpCombo, _ := gtk.ComboBoxTextNew()
	jumpCombo.Append("", i18n.T("(Нет)", "(None)"))
	if allHosts, hErr := store.GetAllHosts(); hErr == nil {
		for _, h := range allHosts {
			if h.Protocol == storage.ProtoSSH {
				jumpCombo.Append(h.ID, fmt.Sprintf("%s (%s)", h.Name, h.Host))
			}
		}
	}
	jumpCombo.SetActiveID("")
	chkJump := addCheckRow(i18n.T("Бастион (Jump):", "Jump Host:"), jumpCombo)

	// 6. KeepAlive
	spinKA, _ := gtk.SpinButtonNewWithRange(0, 600, 5)
	spinKA.SetValue(15)
	chkKA := addCheckRow(i18n.T("KeepAlive (сек):", "KeepAlive (sec):"), spinKA)

	// 7. Auto-SFTP
	switchSFTP, _ := gtk.CheckButtonNewWithLabel(i18n.T("Включить авто-SFTP", "Enable Auto-SFTP"))
	switchSFTP.SetActive(true)
	chkSFTP := addCheckRow(i18n.T("Авто-SFTP:", "Auto-SFTP:"), switchSFTP)

	// 8. Color scheme
	schemeCombo, _ := gtk.ComboBoxTextNew()
	for _, s := range []string{"mate", "dark", "solarized-dark", "solarized-light", "dracula", "nord", "monokai"} {
		schemeCombo.Append(s, s)
	}
	schemeCombo.SetActiveID("mate")
	chkScheme := addCheckRow(i18n.T("Цветовая схема:", "Color Scheme:"), schemeCombo)

	contentArea.PackStart(grid, true, true, 0)

	dlg.Connect("response", func(_ *gtk.Dialog, resp gtk.ResponseType) {
		if resp == gtk.RESPONSE_OK {
			tagsText, _ := entryTags.GetText()
			userText, _ := entryUser.GetText()
			keyText, _ := entryKey.GetText()
			patch := BulkHostPatch{
				ApplyGroup:       chkGroup.GetActive(),
				GroupID:          groupCombo.GetActiveID(),
				ApplyTags:        chkTags.GetActive(),
				TagsMode:         tagsModeCombo.GetActiveID(),
				Tags:             tagsText,
				ApplyUsername:    chkUser.GetActive(),
				Username:         userText,
				ApplyKeyPath:     chkKey.GetActive(),
				KeyPath:          keyText,
				ApplyJumpHost:    chkJump.GetActive(),
				ProxyJumpHost:    jumpCombo.GetActiveID(),
				ApplyKeepAlive:   chkKA.GetActive(),
				KeepAliveSec:     int(spinKA.GetValue()),
				ApplyAutoSFTP:    chkSFTP.GetActive(),
				AutoSFTP:         switchSFTP.GetActive(),
				ApplyColorScheme: chkScheme.GetActive(),
				ColorScheme:      schemeCombo.GetActiveID(),
			}
			for _, id := range hostIDs {
				if h, err := store.GetHost(id); err == nil && h != nil {
					ApplyBulkPatch(h, patch)
					_ = store.SaveHost(h)
				}
			}
			if onSaved != nil {
				onSaved()
			}
		}
		dlg.Destroy()
	})

	dlg.ShowAll()
}
