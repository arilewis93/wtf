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
// also clears the number's media folders, which only this layer can tell apart.
func (s *ScopedDevices) SetSendOnly(ctx context.Context, id string, change domainDevice.SendOnlyChange) error {
	if err := s.own(ctx, id); err != nil {
		return err
	}
	u, _ := auth.UserFrom(ctx)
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
	}
	others, had, err := s.st.OthersSlots(ctx, u.ID, sl.LastPhone)
	if err != nil {
		return err
	}
	signedOut, slots, err := s.sameNumber(ctx, u.ID, id)
	if err != nil {
		return err
	}
	change.Scope = domainChatStorage.SendOnlyScope{OthersSlots: others, SignedOutSlots: signedOut}
	// What is stored under a number somebody else has had as well may be theirs:
	// it is left for them, or for retention, to clear.
	if sl.LastPhone != "" && !had {
		change.Scope.FormerKeys = []string{types.NewJID(sl.LastPhone, types.DefaultUserServer).String()}
	}
	return s.setSendOnly(ctx, id, slots, change, true)
}

// setSendOnly makes a decided change to slot id, records it if audit, and, turning it
// on, clears the media of slots. SigninNumberMu is held.
func (s *ScopedDevices) setSendOnly(ctx context.Context, id string, slots []string, change domainDevice.SendOnlyChange, audit bool) error {
	if change.On {
		for _, slot := range slots {
			has, err := s.hasMedia(slot)
			if err != nil {
				return err
			}
			change.MediaStored = change.MediaStored || has
		}
	}
	if err := s.inner.SetSendOnly(ctx, id, change); err != nil {
		return err
	}
	if audit {
		action := "send_only_off"
		if change.On {
			action = "send_only_on"
		}
		u, _ := auth.UserFrom(ctx)
		_ = s.st.Audit(ctx, store.AuditEvent{UserID: u.ID, ActorID: actorID(ctx), Action: action, DeviceID: id})
	}
	if !change.On {
		return nil
	}
	var errs []error
	for _, slot := range slots {
		// After the setting, so a download that finishes now removes its own file.
		errs = append(errs, media.ClearMessages(s.MediaRoot, slot))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("send only is on, but its media could not all be deleted: %w", err)
	}
	return nil
}

// sameNumber lists the slots of userID that slot id's setting and media are
// shared with: slots is id itself and every other one whose number is the one
// id holds now, signedOut those of them that held it last and hold none now. A
// slot that holds no number now stands alone: which one it gets next is not known.
func (s *ScopedDevices) sameNumber(ctx context.Context, userID, id string) (signedOut, slots []string, err error) {
	slots = []string{id}
	number, _ := phoneNumber(s.numberOf(id))
	if number == "" {
		return nil, slots, nil
	}
	mine, err := s.st.SlotsOf(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	for other, sl := range mine {
		if other == id {
			continue
		}
		now := s.numberOf(other)
		switch n, _ := phoneNumber(now); {
		case n == number:
			slots = append(slots, other)
		case now == "" && sl.LastPhone == number:
			slots, signedOut = append(slots, other), append(signedOut, other)
		}
	}
	return signedOut, slots, nil
}

// numberOf is the JID slot id holds now, "" when it is not linked.
func (s *ScopedDevices) numberOf(id string) string {
	if s.Setting == nil {
		return ""
	}
	_, jid, _ := s.Setting(id)
	return jid
}

// SettleLink is called when slot id has been linked and the link accepted (the
// duplicate-number check has passed), and for every linked slot at startup. Its
// number is known from here on. If the slot is send only, or the account's
// other link of that number is, then the slot becomes send only in its own
// right, so that it stays so when the other link goes, and what this account
// had kept for the number is deleted. A number that is signed out everywhere
// counts by what it was when it signed out; startup does not look at that, as
// the person may have changed it since.
//
// An error means the setting could not be settled: the caller must not leave a
// new link standing.
func (s *ScopedDevices) SettleLink(ctx context.Context, id string, startup bool) error {
	if s.Setting == nil {
		return nil
	}
	owner, err := s.st.OwnerOf(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	u, err := s.st.UserByID(ctx, owner)
	if err != nil {
		return err
	}
	ctx = auth.WithUser(ctx, u)
	SigninNumberMu.Lock()
	defer SigninNumberMu.Unlock()

	// This also matches the account's other live link of the number: another
	// account has none, or the link would not have been accepted.
	on, jid, err := s.Setting(id)
	if err != nil {
		return err
	}
	number, ok := phoneNumber(jid)
	if !ok {
		return nil // not linked any more
	}
	signedOut, slots, err := s.sameNumber(ctx, owner, id)
	if err != nil {
		return err
	}
	if !on && !startup && len(slots) == 1+len(signedOut) {
		for _, other := range signedOut {
			was, _, err := s.Setting(other)
			if err != nil {
				return err
			}
			on = on || was
		}
	}
	if !on {
		return nil
	}
	if err := s.refuseSigninNumber(ctx, id, number); err != nil {
		return err
	}
	others, had, err := s.st.OthersSlots(ctx, owner, number)
	if err != nil {
		return err
	}
	return s.setSendOnly(ctx, id, slots, domainDevice.SendOnlyChange{On: true, ConfirmDelete: true,
		Scope: domainChatStorage.SendOnlyScope{OthersSlots: others, SignedOutSlots: signedOut, NumberShared: had}}, !startup)
}

// SettleLinks settles every slot that is linked now, for startup: a server that
// stopped between a scan and its acceptance never settled that one.
func (s *ScopedDevices) SettleLinks(ctx context.Context) error {
	devs, err := s.inner.ListDevices(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range devs {
		if err := s.SettleLink(ctx, d.ID, true); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.ID, err))
		}
	}
	return errors.Join(errs...)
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
