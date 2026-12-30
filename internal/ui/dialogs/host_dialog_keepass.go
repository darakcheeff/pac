package dialogs

import (
	"fmt"
	"strings"

	"github.com/darakcheeff/pac/internal/engine/keepassxc"
	engineSSH "github.com/darakcheeff/pac/internal/engine/ssh"
	"github.com/darakcheeff/pac/internal/i18n"
	"github.com/darakcheeff/pac/internal/storage"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

// keePassAgentSection holds widgets for KeePassXC Browser Protocol & SSH Agent key pinning.
type keePassAgentSection struct {
	Box              *gtk.Box
	chkUseKPXC       *gtk.CheckButton
	entryKPXCURL     *gtk.Entry
	comboAgentKey    *gtk.ComboBoxText
	chkAgentForward  *gtk.CheckButton
}

func buildKeePassAgentSection(store *storage.Store, host *storage.Host) *keePassAgentSection {
	vbox, _ := gtk.BoxNew(gtk.ORIENTATION_VERTICAL, 10)
	vbox.SetMarginTop(10)
	vbox.SetMarginBottom(10)
	vbox.SetMarginStart(12)
	vbox.SetMarginEnd(12)

	// --- Section 1: KeePassXC Browser Protocol ---
	lblKP, _ := gtk.LabelNew("")
	lblKP.SetMarkup("<b>" + i18n.T("KeePassXC (Browser Protocol — без чтения .kdbx)", "KeePassXC (Browser Protocol — no .kdbx access)") + "</b>")
	lblKP.SetXAlign(0)
	vbox.PackStart(lblKP, false, false, 0)

	chkUseKPXC, _ := gtk.CheckButtonNewWithLabel(i18n.T("Получать логин и пароль из запущенного KeePassXC", "Fetch login and password from running KeePassXC"))
	chkUseKPXC.SetActive(host.UseKeePassXC)
	vbox.PackStart(chkUseKPXC, false, false, 0)

	urlBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 6)
	lblURL, _ := gtk.LabelNew(i18n.T("URL для поиска (опц.):", "Lookup URL (optional):"))
	entryURL, _ := gtk.EntryNew()
	entryURL.SetPlaceholderText("ssh://10.0.0.1")
	entryURL.SetText(host.KeePassXCURL)
	entryURL.SetHExpand(true)
	urlBox.PackStart(lblURL, false, false, 0)
	urlBox.PackStart(entryURL, true, true, 0)
	vbox.PackStart(urlBox, false, false, 0)

	kpActionBox, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 6)
	btnPair, _ := gtk.ButtonNewWithLabel(i18n.T("Привязать / Проверить KeePassXC", "Pair / Test KeePassXC"))
	lblKPStatus, _ := gtk.LabelNew("")
	lblKPStatus.SetXAlign(0)
	lblKPStatus.SetHExpand(true)

	if assoc, _ := keepassxc.LoadAssociation(store); assoc != nil {
		lblKPStatus.SetText(i18n.Tf("Привязан (ID: %s)", "Paired (ID: %s)", assoc.ID))
	} else {
		lblKPStatus.SetText(i18n.T("Не привязан", "Not paired"))
	}

	kpActionBox.PackStart(btnPair, false, false, 0)
	kpActionBox.PackStart(lblKPStatus, true, true, 0)
	vbox.PackStart(kpActionBox, false, false, 0)

	btnPair.Connect("clicked", func() {
		lblKPStatus.SetText(i18n.T("Подключение к KeePassXC...", "Connecting to KeePassXC..."))
		go func() {
			cl, err := keepassxc.Connect("")
			if err != nil {
				glib.IdleAdd(func() {
					lblKPStatus.SetText(i18n.T("Ошибка: ", "Error: ") + err.Error())
				})
				return
			}
			defer cl.Close()

			existing, _ := keepassxc.LoadAssociation(store)
			if existing != nil {
				if err := cl.TestAssociate(existing); err == nil {
					keepassxc.SetRuntimeAssociation(existing)
					glib.IdleAdd(func() {
						lblKPStatus.SetText(i18n.Tf("✅ KeePassXC %s доступен (ID: %s)", "✅ KeePassXC %s connected (ID: %s)", cl.Version(), existing.ID))
					})
					return
				}
			}

			assoc, err := cl.Associate()
			if err != nil {
				glib.IdleAdd(func() {
					lblKPStatus.SetText(i18n.T("Привязка отклонена: ", "Pairing failed: ") + err.Error())
				})
				return
			}
			_ = keepassxc.SaveAssociation(store, assoc)
			keepassxc.SetRuntimeAssociation(assoc)
			glib.IdleAdd(func() {
				lblKPStatus.SetText(i18n.Tf("✅ Привязано к KeePassXC %s (ID: %s)", "✅ Paired with KeePassXC %s (ID: %s)", cl.Version(), assoc.ID))
			})
		}()
	})

	sep, _ := gtk.SeparatorNew(gtk.ORIENTATION_HORIZONTAL)
	vbox.PackStart(sep, false, false, 4)

	// --- Section 2: SSH Agent Key Pinning & Forwarding ---
	lblAgent, _ := gtk.LabelNew("")
	lblAgent.SetMarkup("<b>" + i18n.T("SSH Agent (OpenSSH / KeePassXC Agent)", "SSH Agent (OpenSSH / KeePassXC Agent)") + "</b>")
	lblAgent.SetXAlign(0)
	vbox.PackStart(lblAgent, false, false, 0)

	lblAgentStatus, _ := gtk.LabelNew("")
	lblAgentStatus.SetXAlign(0)
	vbox.PackStart(lblAgentStatus, false, false, 0)

	keyRow, _ := gtk.BoxNew(gtk.ORIENTATION_HORIZONTAL, 6)
	lblPin, _ := gtk.LabelNew(i18n.T("Закрепить ключ агента:", "Pin agent key:"))
	comboKey, _ := gtk.ComboBoxTextNew()
	comboKey.SetHExpand(true)
	btnRefreshKeys, _ := gtk.ButtonNewWithLabel("↻")
	btnRefreshKeys.SetTooltipText(i18n.T("Обновить список ключей из SSH Agent", "Refresh keys from SSH Agent"))
	keyRow.PackStart(lblPin, false, false, 0)
	keyRow.PackStart(comboKey, true, true, 0)
	keyRow.PackStart(btnRefreshKeys, false, false, 0)
	vbox.PackStart(keyRow, false, false, 0)

	populateAgentKeys := func(selectedFP string) {
		comboKey.RemoveAll()
		comboKey.Append("", i18n.T("(Авто — пробовать все ключи агента)", "(Auto — try all agent keys)"))
		sock, keys, err := engineSSH.ListAgentKeys()
		if err != nil {
			lblAgentStatus.SetText(i18n.T("Статус агента: не обнаружен", "Agent status: not detected"))
		} else {
			lblAgentStatus.SetText(i18n.Tf("Статус агента: активен (%d ключей, %s)", "Agent status: active (%d keys, %s)", len(keys), sock))
			found := false
			for _, k := range keys {
				label := fmt.Sprintf("%s  [%s]", k.Comment, k.Fingerprint)
				if strings.TrimSpace(k.Comment) == "" {
					label = fmt.Sprintf("%s  [%s]", k.Type, k.Fingerprint)
				}
				comboKey.Append(k.Fingerprint, label)
				if k.Fingerprint == selectedFP {
					found = true
				}
			}
			if selectedFP != "" && !found {
				comboKey.Append(selectedFP, i18n.Tf("(Сохранённый, не загружен) %s", "(Saved, not loaded) %s", selectedFP))
			}
		}
		comboKey.SetActiveID(selectedFP)
	}
	populateAgentKeys(host.SSHAgentKeyFingerprint)

	btnRefreshKeys.Connect("clicked", func() {
		populateAgentKeys(comboKey.GetActiveID())
	})

	chkForward, _ := gtk.CheckButtonNewWithLabel(i18n.T("Разрешить проброс SSH Agent на этот сервер (-A / AgentForwarding)", "Allow SSH Agent Forwarding to this server (-A)"))
	chkForward.SetActive(host.SSHAgentForwarding)
	vbox.PackStart(chkForward, false, false, 0)

	return &keePassAgentSection{
		Box:             vbox,
		chkUseKPXC:      chkUseKPXC,
		entryKPXCURL:    entryURL,
		comboAgentKey:   comboKey,
		chkAgentForward: chkForward,
	}
}

func (s *keePassAgentSection) applyToHost(host *storage.Host) {
	if s == nil || host == nil {
		return
	}
	host.UseKeePassXC = s.chkUseKPXC.GetActive()
	urlTxt, _ := s.entryKPXCURL.GetText()
	host.KeePassXCURL = strings.TrimSpace(urlTxt)
	host.SSHAgentKeyFingerprint = strings.TrimSpace(s.comboAgentKey.GetActiveID())
	host.SSHAgentForwarding = s.chkAgentForward.GetActive()
}
