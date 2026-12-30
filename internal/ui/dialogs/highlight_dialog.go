package dialogs

import (
	"encoding/json"
	"strings"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/session"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/gtk"
)

// ShowHighlightRulesDialog opens a non-blocking dialog to configure regex terminal highlight rules.
func ShowHighlightRulesDialog(parent *gtk.Window, store *storage.Store, onSaved func(enabled bool, rules []session.HighlightRule)) {
	enabled, rules := session.GetGlobalHighlightConfig()

	dlg, err := gtk.DialogNew()
	if err != nil {
		return
	}
	dlg.SetTitle(i18n.T("Подсветка текста в терминале (Regex)", "Terminal Text Highlighting (Regex)"))
	if parent != nil {
		dlg.SetTransientFor(parent)
	}
	dlg.SetDefaultSize(560, 380)
	dlg.AddButton(i18n.T("Сбросить", "Reset Defaults"), gtk.RESPONSE_REJECT)
	dlg.AddButton(i18n.T("Отмена", "Cancel"), gtk.RESPONSE_CANCEL)
	dlg.AddButton(i18n.T("Сохранить", "Save"), gtk.RESPONSE_OK)

	contentArea, _ := dlg.GetContentArea()
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 8)
	vbox.SetMarginTop(10)
	vbox.SetMarginBottom(10)
	vbox.SetMarginStart(12)
	vbox.SetMarginEnd(12)

	chkEnabled, _ := gtk.CheckButtonNewWithLabel(i18n.T(
		"Включить подсветку вывода по Regex (автоматически отключается в vim/htop/TUI)",
		"Enable Regex output highlighting (auto-disabled inside vim/htop/TUI)",
	))
	chkEnabled.SetActive(enabled)
	vbox.PackStart(chkEnabled, false, false, 0)

	// Editable list container
	scrolled, _ := gtk.ScrolledWindowNew(nil, nil)
	scrolled.SetPolicy(gtk.POLICY_AUTOMATIC, gtk.POLICY_AUTOMATIC)
	scrolled.SetShadowType(gtk.SHADOW_IN)
	scrolled.SetVExpand(true)

	rulesBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	rulesBox.SetMarginTop(6)
	rulesBox.SetMarginBottom(6)
	rulesBox.SetMarginStart(6)
	rulesBox.SetMarginEnd(6)
	scrolled.Add(rulesBox)
	vbox.PackStart(scrolled, true, true, 0)

	type rowWidgets struct {
		chk     *gtk.CheckButton
		name    *gtk.Entry
		pattern *gtk.Entry
		color   *gtk.ComboBoxText
		box     *gtk.Box
	}
	var rows []*rowWidgets

	var addRuleRow func(r session.HighlightRule)
	addRuleRow = func(r session.HighlightRule) {
		hb, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 4)

		chk, _ := gtk.CheckButtonNew()
		chk.SetActive(r.Enabled)
		hb.PackStart(chk, false, false, 0)

		eName, _ := gtk.EntryNew()
		eName.SetWidthChars(12)
		eName.SetPlaceholderText(i18n.T("Имя", "Name"))
		eName.SetText(r.Name)
		hb.PackStart(eName, false, false, 0)

		ePat, _ := gtk.EntryNew()
		ePat.SetHExpand(true)
		ePat.SetPlaceholderText(i18n.T("Regex паттерн", "Regex pattern"))
		ePat.SetText(r.Pattern)
		hb.PackStart(ePat, true, true, 0)

		cColor, _ := gtk.ComboBoxTextNew()
		for _, c := range []string{"red", "yellow", "green", "cyan", "magenta", "blue"} {
			cColor.Append(c, c)
		}
		if r.Color == "" {
			r.Color = "yellow"
		}
		cColor.SetActiveID(r.Color)
		hb.PackStart(cColor, false, false, 0)

		rw := &rowWidgets{chk: chk, name: eName, pattern: ePat, color: cColor, box: hb}
		delBtn, _ := gtk.ButtonNewWithLabel("×")
		delBtn.Connect("clicked", func() {
			rulesBox.Remove(hb)
			for i, item := range rows {
				if item == rw {
					rows = append(rows[:i], rows[i+1:]...)
					break
				}
			}
		})
		hb.PackStart(delBtn, false, false, 0)

		rows = append(rows, rw)
		rulesBox.PackStart(hb, false, false, 0)
		hb.ShowAll()
	}

	for _, r := range rules {
		addRuleRow(r)
	}

	addBtn, _ := gtk.ButtonNewWithLabel(i18n.T("+ Добавить правило", "+ Add Rule"))
	addBtn.Connect("clicked", func() {
		addRuleRow(session.HighlightRule{Name: "Custom", Pattern: "", Color: "magenta", Enabled: true})
	})
	vbox.PackStart(addBtn, false, false, 0)

	contentArea.PackStart(vbox, true, true, 0)

	dlg.Connect("response", func(_ *gtk.Dialog, resp gtk.ResponseType) {
		switch resp {
		case gtk.RESPONSE_REJECT:
			for _, rw := range rows {
				rulesBox.Remove(rw.box)
			}
			rows = nil
			for _, r := range session.DefaultHighlightRules() {
				addRuleRow(r)
			}
			return
		case gtk.RESPONSE_OK:
			var out []session.HighlightRule
			for _, rw := range rows {
				n, _ := rw.name.GetText()
				p, _ := rw.pattern.GetText()
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				out = append(out, session.HighlightRule{
					Name:    strings.TrimSpace(n),
					Pattern: p,
					Color:   rw.color.GetActiveID(),
					Enabled: rw.chk.GetActive(),
				})
			}
			isEn := chkEnabled.GetActive()
			session.SetGlobalHighlightConfig(isEn, out)
			if store != nil {
				val := "0"
				if isEn {
					val = "1"
				}
				_ = store.SaveSetting("highlight_enabled", val)
				if data, err := json.Marshal(out); err == nil {
					_ = store.SaveSetting("highlight_rules_json", string(data))
				}
			}
			if onSaved != nil {
				onSaved(isEn, out)
			}
		}
		dlg.Destroy()
	})

	dlg.ShowAll()
}
