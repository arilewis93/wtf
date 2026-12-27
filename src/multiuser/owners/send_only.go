package owners

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/auth"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/media"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"go.mau.fi/whatsmeow/types"
)

// SigninNumberMu is held while a number is made send only and while the
// sign-in number is chosen. Each checks what the other writes, so without it
// the two at once could leave a send-only sign-in number: nobody could sign in.
var SigninNumberMu sync.Mutex

// SetSendOnly turns "send only" on or off for one of the caller's numbers. On
// also clears the number's media folder, which only this layer can tell apart.
func (s *ScopedDevices) SetSendOnly(ctx context.Context, id string, change domainDevice.SendOnlyChange) error {
	if err := s.own(ctx, id); err != nil {
		return err
	}
	SigninNumberMu.Lock()
	defer SigninNumberMu.Unlock()
	sl, err := s.st.SlotOf(ctx, id)
	if err != nil {
		return err
	}
	if change.On {
		if err := s.refuseSigninNumber(ctx, id, sl.LastPhone); err != nil {
			return err
		}
		if change.MediaStored, err = s.hasMedia(id); err != nil {
			return err
		}
	}
	u, _ := auth.UserFrom(ctx)
	others, had, err := s.st.OthersSlots(ctx, u.ID, sl.LastPhone)
	if err != nil {
		return err
	}
	change.Scope = domainChatStorage.SendOnlyScope{OthersSlots: others}
	// What is stored under a number somebody else has had as well may be theirs:
	// it is left for them, or for retention, to clear.
	if sl.LastPhone != "" && !had {
		change.Scope.FormerKeys = []string{types.NewJID(sl.LastPhone, types.DefaultUserServer).String()}
	}
	if err := s.inner.SetSendOnly(ctx, id, change); err != nil {
		return err
	}
	action := "send_only_off"
	if change.On {
		action = "send_only_on"
	}
	_ = s.st.Audit(ctx, store.AuditEvent{UserID: u.ID, ActorID: actorID(ctx), Action: action, DeviceID: id})
	if change.On {
		// After the setting, so a download that finishes now removes its own file.
		if err := media.ClearMessages(s.MediaRoot, id); err != nil {
			return fmt.Errorf("send only is on, but its media could not all be deleted: %w", err)
		}
	}
	return nil
}

// refuseSigninNumber also covers the sign-in number linked a second time: the
// two slots share one store, so one cannot be send only without the other.
func (s *ScopedDevices) refuseSigninNumber(ctx context.Context, id, phone string) error {
	signin, _, err := s.st.Setting(ctx, store.SettingServiceDeviceID)
	if err != nil {
		return err
	}
	if signin == "" {
		return nil
	}
	if signin == id {
		return pkgError.ErrSendOnlyServiceNumber
	}
	sl, err := s.st.SlotOf(ctx, signin)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if phone != "" && sl.LastPhone == phone {
		return pkgError.ErrSendOnlyServiceNumber
	}
	return nil
}

func (s *ScopedDevices) hasMedia(id string) (bool, error) {
	if s.MediaRoot == "" {
		return false, nil
	}
	entries, err := os.ReadDir(filepath.Join(s.MediaRoot, id))
	if os.IsNotExist(err) {
		return false, nil
	}
	for _, e := range entries {
		if e.Name() != media.QRCodeDir { // the code on screen is not a message
			return true, err
		}
	}
	return false, err
}
