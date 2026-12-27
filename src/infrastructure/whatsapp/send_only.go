package whatsapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// WTF: send-only numbers. A send-only number sends, and stays linked, but what
// arrives on it is acknowledged by whatsmeow and then dropped here, before
// anything logs, stores, downloads or forwards it. The database refuses the
// rows as well (chatstorage/sqlite_repository_send_only.go).

// sendOnlyAnswer is a setting as it was last read or saved, and for which number.
type sendOnlyAnswer struct {
	jid string
	on  bool
}

// rememberSendOnly keeps what was just saved.
func (i *DeviceInstance) rememberSendOnly(on bool) {
	i.sendOnly.Store(&sendOnlyAnswer{jid: i.JID(), on: on})
}

// SendOnly reports whether inst is send only. The database is the authority.
// While it cannot be read, the last answer read for the same number stands, so
// an ordinary number goes on as it was. With none, the answer is yes: storing a
// private message cannot be undone. When the slot has no row any more (just
// unlinked), the last answer stands too, so events still in flight are not
// stored.
func SendOnly(inst *DeviceInstance) bool {
	if inst == nil {
		return false
	}
	last := inst.sendOnly.Load()
	repo := inst.GetChatStorage()
	if repo == nil {
		return last != nil && last.on
	}
	on, found, err := repo.DeviceSendOnly(inst.ID(), inst.JID(), inst.ADJID())
	if err != nil {
		if last != nil && last.jid == inst.JID() {
			logrus.WithError(err).Warnf("[WTF] send only: could not read the setting of %s, so it stays as last read", inst.ID())
			return last.on
		}
		logrus.WithError(err).Errorf("[WTF] send only: could not read the setting of %s, so nothing is stored", inst.ID())
		return true
	}
	if !found {
		return last != nil && last.on
	}
	// Only if nothing newer was remembered while this was being read: an older
	// "off" must not stand in for a newer "on" when the next read fails.
	if !inst.sendOnly.CompareAndSwap(last, &sendOnlyAnswer{jid: inst.JID(), on: on}) {
		if now := inst.sendOnly.Load(); now != nil && now.jid == inst.JID() {
			return now.on
		}
	}
	return on
}

// SendOnlyFromContext is SendOnly for the device a request acts for.
func SendOnlyFromContext(ctx context.Context) bool {
	inst, ok := DeviceFromContext(ctx)
	return ok && SendOnly(inst)
}

// linkEvent lists the events about the link itself, which every number needs.
// Anything not listed is about chats, so an event type added later is dropped
// for a send-only number until somebody decides otherwise.
func linkEvent(evt any) bool {
	switch evt.(type) {
	case *events.PairSuccess, *events.PairPasskeyRequest, *events.PairPasskeyConfirmation, *events.PairPasskeyError,
		*events.Connected, *events.PushNameSetting, *events.AppStateSyncComplete, *events.LoggedOut, *events.StreamReplaced:
		return true
	}
	return false
}

// downloadMedia fetches a file from WhatsApp; tests replace it.
var downloadMedia = utils.ExtractMedia

// saveMedia is where every arriving file is downloaded. A file whose number was
// made send only while it downloaded is removed again: the switch had already
// cleared the rest.
func saveMedia(ctx context.Context, client *whatsmeow.Client, dir string, file whatsmeow.DownloadableMessage) (utils.ExtractedMedia, error) {
	extracted, err := downloadMedia(ctx, client, dir, file)
	if err == nil && SendOnlyFromContext(ctx) {
		_ = os.Remove(extracted.MediaPath)
		return utils.ExtractedMedia{}, errMadeSendOnly
	}
	return extracted, err
}

var errMadeSendOnly = errors.New("the number was made send only")

// SetSendOnly turns send only on or off for a slot. On also deletes what is
// stored for the number, history dumps included; asking again when it is
// already on clears again. scope: see SetDeviceSendOnly.
func (m *DeviceManager) SetSendOnly(deviceID string, on bool, scope domainChatStorage.SendOnlyScope) error {
	inst, ok := m.GetDevice(deviceID)
	if !ok || m.storage == nil {
		return m.missing(deviceID)
	}
	// Between pairing and the first connect only the live client knows the
	// number: save it first, so the database rule and the delete both match it.
	inst.UpdateStateFromClient()
	if inst.JID() != "" {
		m.persistInstanceRecord(inst)
	}
	// Saved and remembered in one go, so two changes at once end the same in both.
	m.sendOnlyMu.Lock()
	defer m.sendOnlyMu.Unlock()
	if err := m.storage.SetDeviceSendOnly(inst.ID(), on, scope); err != nil {
		return err
	}
	// Every slot of the number remembers it, for when the setting cannot be read.
	for _, other := range m.ListDevices() {
		if other == inst || (inst.JID() != "" && other.JID() == inst.JID()) ||
			(other.JID() == "" && slices.Contains(scope.SignedOutSlots, other.ID())) {
			other.rememberSendOnly(on)
		}
	}
	if !on || scope.NumberShared {
		return nil
	}
	jids := []string{inst.JID(), inst.ADJID()}
	for _, k := range scope.FormerKeys {
		// Another slot's number now: its files stay, as its rows did.
		if _, taken, err := m.storage.DeviceSendOnly(k); err != nil {
			return err
		} else if !taken {
			jids = append(jids, k)
		}
	}
	return removeHistoryDumps(jids)
}

// SendOnlySetting reads slot deviceID's setting and number from the database
// and says so when it cannot: SendOnly's "yes" then must not lead to a delete.
func (m *DeviceManager) SendOnlySetting(deviceID string) (on bool, jid string, err error) {
	inst, ok := m.GetDevice(deviceID)
	if rec := m.heldBack(deviceID); !ok && rec != nil {
		return rec.SendOnly, rec.JID, pkgError.ErrDevicesLoading // still linked, so not to be taken for signed out
	}
	if !ok || inst == nil || m.storage == nil {
		return false, "", nil
	}
	inst.UpdateStateFromClient()
	on, _, err = m.storage.DeviceSendOnly(inst.ID(), inst.JID(), inst.ADJID())
	return on, inst.JID(), err
}

// settleSendOnly runs as a slot is paired on a server without accounts (with
// them, owners.ScopedDevices.SettleLink does, once the link is accepted). A
// send-only slot's number is known now, so what was kept for it goes, and a
// slot paired to a number that is send only becomes so itself.
func settleSendOnly(m *DeviceManager, inst *DeviceInstance) {
	on, jid, err := m.SendOnlySetting(inst.ID())
	if err == nil && on && jid != "" {
		err = m.SetSendOnly(inst.ID(), true, domainChatStorage.SendOnlyScope{})
	}
	if err != nil {
		logrus.WithError(err).Errorf("[WTF] send only: could not settle %s after it was linked", inst.ID())
	}
}

// removeHistoryDumps deletes the history files written for the numbers in
// jids: "history-<startup>-<number>[:<device>]@<server>-<id>-<type>.json".
func removeHistoryDumps(jids []string) error {
	var errs []error
	for _, raw := range jids {
		jid, err := types.ParseJID(raw)
		if err != nil || jid.User == "" || !strings.Contains(raw, "@") {
			continue
		}
		mine := regexp.MustCompile(`^history-\d+-` + regexp.QuoteMeta(jid.User) + `(\.\d+)?(:\d+)?@`)
		entries, err := os.ReadDir(config.PathStorages)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !mine.MatchString(e.Name()) {
				continue
			}
			if err := os.Remove(filepath.Join(config.PathStorages, e.Name())); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
