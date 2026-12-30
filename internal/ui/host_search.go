package ui

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

const (
	hostSearchDebounceMs = 100
	maxHostSearchHistory = 10
)

// hostSearchEntry caches normalized lowercase search tokens for a single host.
type hostSearchEntry struct {
	Host        storage.Host
	SearchBlob  string
	ProtocolLow string
	Tags        []string
}

// ParseHostTags splits a comma-separated tag string into deduplicated, lowercase trimmed tags.
func ParseHostTags(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool, len(parts))
	var out []string
	for _, p := range parts {
		t := strings.ToLower(strings.TrimSpace(p))
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// BuildHostSearchEntry precomputes lowercase search text and tags for fast filtering.
func BuildHostSearchEntry(h storage.Host) hostSearchEntry {
	tags := ParseHostTags(h.Tags)
	blob := strings.ToLower(strings.Join([]string{
		h.Name,
		h.Host,
		h.Username,
		h.Description,
		string(h.Protocol),
		h.Tags,
	}, " "))
	return hostSearchEntry{
		Host:        h,
		SearchBlob:  blob,
		ProtocolLow: strings.ToLower(string(h.Protocol)),
		Tags:        tags,
	}
}

// MatchesHostFilter reports whether a cached host entry matches query, protocol, and tag filters.
func MatchesHostFilter(e hostSearchEntry, query, protoFilter, tagFilter string) bool {
	if protoFilter != "" && protoFilter != "all" {
		if e.ProtocolLow != strings.ToLower(protoFilter) {
			return false
		}
	}
	if tagFilter != "" && tagFilter != "all" {
		wantTag := strings.ToLower(strings.TrimSpace(tagFilter))
		found := false
		for _, t := range e.Tags {
			if t == wantTag {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return true
	}
	for _, token := range strings.Fields(q) {
		if !strings.Contains(e.SearchBlob, token) {
			return false
		}
	}
	return true
}

// HostSearchBar provides debounced host-tree search with protocol/tag filters and query history.
type HostSearchBar struct {
	Box         *gtk.Box
	Entry       *gtk.SearchEntry
	FilterBtn   *gtk.ToggleButton
	Popover     *gtk.Popover
	ProtoCombo  *gtk.ComboBoxText
	TagCombo    *gtk.ComboBoxText
	HistoryBox  *gtk.Box
	ClearBtn    *gtk.Button

	store          *storage.Store
	onFilterChange func()
	debounceHandle glib.SourceHandle
	history        []string
	suppressChange bool
}

func NewHostSearchBar(store *storage.Store, onFilterChange func()) *HostSearchBar {
	box, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 2)
	box.SetMarginTop(2)
	box.SetMarginBottom(2)

	entry, _ := gtk.SearchEntryNew()
	entry.SetPlaceholderText(i18n.T("Поиск хостов, тегов...", "Search hosts, tags..."))
	entry.SetHExpand(true)
	box.PackStart(entry, true, true, 0)

	filterBtn, _ := gtk.ToggleButtonNew()
	filterIcon, _ := gtk.ImageNewFromIconName("preferences-system-symbolic", gtk.ICON_SIZE_MENU)
	filterBtn.SetImage(filterIcon)
	filterBtn.SetTooltipText(i18n.T("Фильтры (протокол, теги, история)", "Filters (protocol, tags, history)"))
	filterBtn.SetRelief(gtk.RELIEF_NONE)
	box.PackStart(filterBtn, false, false, 0)

	pop, _ := gtk.PopoverNew(filterBtn)
	popBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 6)
	popBox.SetMarginTop(8)
	popBox.SetMarginBottom(8)
	popBox.SetMarginStart(10)
	popBox.SetMarginEnd(10)
	popBox.SetSizeRequest(220, -1)

	// Protocol filter
	lblProto, _ := gtk.LabelNew(i18n.T("Протокол:", "Protocol:"))
	lblProto.SetXAlign(0)
	protoCombo, _ := gtk.ComboBoxTextNew()
	protoCombo.Append("all", i18n.T("Все протоколы", "All protocols"))
	protoCombo.Append("ssh", "SSH")
	protoCombo.Append("rdp", "RDP")
	protoCombo.Append("vnc", "VNC")
	protoCombo.Append("telnet", "Telnet")
	protoCombo.Append("serial", "Serial")
	protoCombo.Append("local", "Local")
	protoCombo.SetActiveID("all")
	popBox.PackStart(lblProto, false, false, 0)
	popBox.PackStart(protoCombo, false, false, 0)

	// Tag filter
	lblTag, _ := gtk.LabelNew(i18n.T("Тег:", "Tag:"))
	lblTag.SetXAlign(0)
	tagCombo, _ := gtk.ComboBoxTextNew()
	tagCombo.Append("all", i18n.T("Все теги", "All tags"))
	tagCombo.SetActiveID("all")
	popBox.PackStart(lblTag, false, false, 0)
	popBox.PackStart(tagCombo, false, false, 0)

	// Clear filters button
	clearBtn, _ := gtk.ButtonNewWithLabel(i18n.T("Сбросить фильтры", "Reset filters"))
	popBox.PackStart(clearBtn, false, false, 2)

	sep, _ := gtk.SeparatorNew(gtk.ORIENTATION_HORIZONTAL)
	popBox.PackStart(sep, false, false, 2)

	// History section
	lblHist, _ := gtk.LabelNew(i18n.T("История поиска:", "Recent searches:"))
	lblHist.SetXAlign(0)
	popBox.PackStart(lblHist, false, false, 0)

	historyBox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 2)
	popBox.PackStart(historyBox, false, false, 0)

	pop.Add(popBox)

	sb := &HostSearchBar{
		Box:            box,
		Entry:          entry,
		FilterBtn:      filterBtn,
		Popover:        pop,
		ProtoCombo:     protoCombo,
		TagCombo:       tagCombo,
		HistoryBox:     historyBox,
		ClearBtn:       clearBtn,
		store:          store,
		onFilterChange: onFilterChange,
	}

	sb.loadHistory()
	sb.rebuildHistoryMenu()

	filterBtn.Connect("toggled", func() {
		if filterBtn.GetActive() {
			popBox.ShowAll()
			pop.Popup()
		} else {
			pop.Popdown()
		}
	})
	pop.Connect("closed", func() {
		if filterBtn.GetActive() {
			filterBtn.SetActive(false)
		}
	})

	entry.Connect("search-changed", func() {
		if sb.suppressChange {
			return
		}
		sb.scheduleDebouncedFilter()
	})
	entry.Connect("activate", func() {
		q := sb.Query()
		if q != "" {
			sb.recordHistory(q)
		}
		sb.triggerImmediate()
	})

	protoCombo.Connect("changed", func() {
		if sb.suppressChange {
			return
		}
		sb.updateFilterIndicator()
		sb.triggerImmediate()
	})
	tagCombo.Connect("changed", func() {
		if sb.suppressChange {
			return
		}
		sb.updateFilterIndicator()
		sb.triggerImmediate()
	})
	clearBtn.Connect("clicked", func() {
		sb.suppressChange = true
		sb.Entry.SetText("")
		sb.ProtoCombo.SetActiveID("all")
		sb.TagCombo.SetActiveID("all")
		sb.suppressChange = false
		sb.updateFilterIndicator()
		sb.triggerImmediate()
		pop.Popdown()
	})

	return sb
}

func (sb *HostSearchBar) Query() string {
	if sb == nil || sb.Entry == nil {
		return ""
	}
	t, _ := sb.Entry.GetText()
	return strings.TrimSpace(t)
}

func (sb *HostSearchBar) ProtocolFilter() string {
	if sb == nil || sb.ProtoCombo == nil {
		return "all"
	}
	id := sb.ProtoCombo.GetActiveID()
	if id == "" {
		return "all"
	}
	return id
}

func (sb *HostSearchBar) TagFilter() string {
	if sb == nil || sb.TagCombo == nil {
		return "all"
	}
	id := sb.TagCombo.GetActiveID()
	if id == "" {
		return "all"
	}
	return id
}

func (sb *HostSearchBar) IsActive() bool {
	return sb.Query() != "" || sb.ProtocolFilter() != "all" || sb.TagFilter() != "all"
}

func (sb *HostSearchBar) updateFilterIndicator() {
	if sb.FilterBtn == nil {
		return
	}
	hasFilter := sb.ProtocolFilter() != "all" || sb.TagFilter() != "all"
	sc, err := sb.FilterBtn.GetStyleContext()
	if err == nil {
		if hasFilter {
			sc.AddClass("suggested-action")
		} else {
			sc.RemoveClass("suggested-action")
		}
	}
}

func (sb *HostSearchBar) scheduleDebouncedFilter() {
	if sb.debounceHandle != 0 {
		glib.SourceRemove(sb.debounceHandle)
		sb.debounceHandle = 0
	}
	sb.debounceHandle = glib.TimeoutAdd(hostSearchDebounceMs, func() bool {
		sb.debounceHandle = 0
		if sb.onFilterChange != nil {
			sb.onFilterChange()
		}
		return false
	})
}

func (sb *HostSearchBar) triggerImmediate() {
	if sb.debounceHandle != 0 {
		glib.SourceRemove(sb.debounceHandle)
		sb.debounceHandle = 0
	}
	if sb.onFilterChange != nil {
		sb.onFilterChange()
	}
}

// RefreshAvailableTags updates the tag filter dropdown from the current cached host index.
func (sb *HostSearchBar) RefreshAvailableTags(entries []hostSearchEntry) {
	if sb == nil || sb.TagCombo == nil {
		return
	}
	tagSet := make(map[string]bool)
	for _, e := range entries {
		for _, t := range e.Tags {
			tagSet[t] = true
		}
	}
	tags := make([]string, 0, len(tagSet))
	for t := range tagSet {
		tags = append(tags, t)
	}
	sort.Strings(tags)

	prev := sb.TagFilter()
	sb.suppressChange = true
	sb.TagCombo.RemoveAll()
	sb.TagCombo.Append("all", i18n.T("Все теги", "All tags"))
	for _, t := range tags {
		sb.TagCombo.Append(t, "#"+t)
	}
	if prev != "" && (prev == "all" || tagSet[prev]) {
		sb.TagCombo.SetActiveID(prev)
	} else {
		sb.TagCombo.SetActiveID("all")
	}
	sb.suppressChange = false
	sb.updateFilterIndicator()
}

func (sb *HostSearchBar) loadHistory() {
	if sb.store == nil {
		return
	}
	if raw, err := sb.store.GetSetting("host_search_history"); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &sb.history)
	}
}

func (sb *HostSearchBar) recordHistory(q string) {
	q = strings.TrimSpace(q)
	if q == "" {
		return
	}
	var updated []string
	updated = append(updated, q)
	for _, old := range sb.history {
		if !strings.EqualFold(old, q) {
			updated = append(updated, old)
		}
		if len(updated) >= maxHostSearchHistory {
			break
		}
	}
	sb.history = updated
	if sb.store != nil {
		if data, err := json.Marshal(sb.history); err == nil {
			_ = sb.store.SaveSetting("host_search_history", string(data))
		}
	}
	sb.rebuildHistoryMenu()
}

func (sb *HostSearchBar) rebuildHistoryMenu() {
	if sb.HistoryBox == nil {
		return
	}
	sb.HistoryBox.GetChildren().Foreach(func(item interface{}) {
		if w, ok := item.(gtk.IWidget); ok {
			sb.HistoryBox.Remove(w)
		}
	})
	if len(sb.history) == 0 {
		lbl, _ := gtk.LabelNew(i18n.T("Пусто", "Empty"))
		lbl.SetXAlign(0)
		lbl.SetSensitive(false)
		sb.HistoryBox.PackStart(lbl, false, false, 0)
		return
	}
	for _, q := range sb.history {
		queryCopy := q
		btn, _ := gtk.ButtonNewWithLabel(queryCopy)
		btn.SetRelief(gtk.RELIEF_NONE)
		if child, err := btn.GetChild(); err == nil {
			if lbl, ok := child.(*gtk.Label); ok {
				lbl.SetXAlign(0)
			}
		}
		btn.Connect("clicked", func() {
			sb.Entry.SetText(queryCopy)
			sb.Popover.Popdown()
			sb.triggerImmediate()
		})
		sb.HistoryBox.PackStart(btn, false, false, 0)
	}
}
