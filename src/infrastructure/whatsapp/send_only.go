package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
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

// SendOnly reports whether inst is send only. The database is the authority.
// A setting that cannot be read counts as send only: storing a private message
// cannot be undone. When the slot has no row any more (just unlinked), the last
// answer stands, so events still in flight are not stored.
func SendOnly(inst *DeviceInstance) bool {
	if inst == nil {
		return false
	}
	repo := inst.GetChatStorage()
	if repo == nil {
		return inst.sendOnly.Load()
	}
	on, found, err := repo.DeviceSendOnly(inst.ID(), inst.JID(), inst.ADJID())
	if err != nil {
		logrus.WithError(err).Errorf("[WTF] send only: could not read the setting of %s, so nothing is stored", inst.ID())
		return true
	}
	if !found {
		return inst.sendOnly.Load()
	}
	inst.sendOnly.Store(on)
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

// MediaDirHook, when set (multi-user mode only), is the folder a number's
// arriving files are saved in.
var MediaDirHook func(ctx context.Context) (dir string, ok bool)

// downloadMedia fetches a file from WhatsApp; tests replace it.
var downloadMedia = utils.ExtractMedia

// saveMedia is where every arriving file is downloaded: into fallback, or its
// number's own folder when there is one. A file whose number was made send only
// while it downloaded is removed again: the switch had already cleared the rest.
func saveMedia(ctx context.Context, client *whatsmeow.Client, fallback string, file whatsmeow.DownloadableMessage) (utils.ExtractedMedia, error) {
	dir := fallback
	if MediaDirHook != nil {
		if own, ok := MediaDirHook(ctx); ok && own != "" {
			if err := os.MkdirAll(own, 0o755); err != nil {
				return utils.ExtractedMedia{}, err
			}
			dir = own
		}
	}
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
		return fmt.Errorf("device %s not found", deviceID)
	}
	// Between pairing and the first connect only the live client knows the
	// number: save it first, so the database rule and the delete both match it.
	inst.UpdateStateFromClient()
	if inst.JID() != "" {
		m.persistInstanceRecord(inst)
	}
	if err := m.storage.SetDeviceSendOnly(inst.ID(), on, scope); err != nil {
		return err
	}
	inst.sendOnly.Store(on)
	if !on {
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
