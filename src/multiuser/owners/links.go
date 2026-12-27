package owners

import (
	"context"
	"errors"
	"fmt"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"go.mau.fi/whatsmeow/types"
)

// setLink says whether the link d holds was accepted. It goes by the exact link
// (number and device), so one nobody has checked is never called linked.
func (s *ScopedDevices) setLink(d *domainDevice.Device, sl store.Slot) {
	if s.LinkOf == nil {
		return
	}
	now := s.LinkOf(d.ID)
	switch {
	case now != "" && now == sl.AcceptedJID:
		d.Link = domainDevice.LinkLinked
	case sl.Refusal != "":
		d.Link, d.LinkRefusal, d.LinkRefusedAt = domainDevice.LinkRefused, sl.Refusal, sl.RefusalAt
	case now != "":
		d.Link = domainDevice.LinkChecking
	default:
		d.Link = domainDevice.LinkUnlinked
	}
}

// CheckLinks is for startup, before any number connects. A server that stopped
// between a scan and its check left a link nobody accepted. If another account
// has the same number, that link is refused as it would have been then, before
// its settings can touch the other account's number. Every other link is
// settled (SettleLink) and accepted.
//
// Of two accounts' links the accepted one stays. Releases before AcceptLink
// recorded none; then the slot that has been in use with the number stays, and
// failing that the older link, which is the one with the lower device number:
// WhatsApp counts them up.
func (s *ScopedDevices) CheckLinks(ctx context.Context, src PairSource) error {
	type link struct {
		id, jid, owner string
		claim          int // 2: accepted; 1: in use with this number before; 0: neither
		device         uint16
	}
	var errs []error
	byNumber := map[string][]link{}
	for _, d := range src.Paired() {
		jid, err := types.ParseJID(s.linkOf(d))
		if err != nil || jid.User == "" {
			continue // not linked
		}
		sl, err := s.st.SlotOf(ctx, d.ID)
		if errors.Is(err, store.ErrNotFound) {
			continue // nobody's
		}
		owner, err2 := s.st.OwnerOf(ctx, d.ID)
		if err := errors.Join(err, err2); err != nil {
			// Who has which number is not known, so nothing is copied.
			return fmt.Errorf("checking the link of %s: %w", d.ID, err)
		}
		claim := 0
		if jid.String() == sl.AcceptedJID {
			claim = 2
		} else if sl.LastPhone == jid.User {
			claim = 1
		}
		byNumber[jid.User] = append(byNumber[jid.User], link{id: d.ID, jid: jid.String(), owner: owner, claim: claim, device: jid.Device})
	}
	for _, links := range byNumber {
		keep := links[0]
		for _, l := range links[1:] {
			if l.claim > keep.claim || l.claim == keep.claim && l.device < keep.device {
				keep = l
			}
		}
		clean := true
		for _, l := range links {
			if l.owner == keep.owner {
				continue
			}
			if _, err := refuse(ctx, src, s.st, l.owner, l.id, "device_link_refused_duplicate", nil); err != nil {
				errs, clean = append(errs, err), false
			}
		}
		if !clean {
			continue // the other link still stands: settling would copy its setting
		}
		for _, l := range links {
			if l.owner != keep.owner {
				continue
			}
			err := s.SettleLink(ctx, l.id, true)
			if err == nil {
				err = s.st.AcceptLink(ctx, l.id, l.jid)
			}
			if err != nil { // reported only: a start logs nobody out over a setting
				errs = append(errs, fmt.Errorf("%s: %w", l.id, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *ScopedDevices) linkOf(d PairedDevice) string {
	if s.LinkOf != nil {
		return s.LinkOf(d.ID)
	}
	return d.JID
}

// RefuseSetting refuses the link of slot id because its send-only setting could
// not be settled, for the reason in cause.
func (s *ScopedDevices) RefuseSetting(ctx context.Context, src PairSource, id string, cause error) error {
	reason := store.RefusalUnreadable
	if errors.Is(cause, pkgError.ErrSendOnlyServiceNumber) {
		reason = store.RefusalSendOnly
	}
	_ = s.st.RecordRefusal(ctx, id, reason)
	return src.Logout(ctx, id)
}
