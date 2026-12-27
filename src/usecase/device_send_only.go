package usecase

import (
	"context"
	"errors"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
)

// WTF: SetSendOnly turns "send only" on or off. The one place that decides
// whether the caller still has to confirm the delete.
func (s *serviceDevice) SetSendOnly(_ context.Context, deviceID string, change domainDevice.SendOnlyChange) error {
	if s.manager == nil {
		return pkgError.ErrDeviceNotFound
	}
	inst, ok := s.manager.GetDevice(deviceID)
	if !ok {
		return pkgError.ErrDeviceNotFound
	}
	if change.On && !change.ConfirmDelete {
		stored := change.MediaStored
		if repo := inst.GetChatStorage(); repo != nil && !stored {
			n, err := repo.CountDeviceContent(inst.ID(), change.Scope)
			if err != nil {
				return numberInUse(err)
			}
			stored = n > 0
		}
		if stored {
			return pkgError.ErrSendOnlyConfirmDelete
		}
	}
	return numberInUse(s.manager.SetSendOnly(inst.ID(), change.On, change.Scope))
}

func numberInUse(err error) error {
	if errors.Is(err, domainChatStorage.ErrNumberInUse) {
		return pkgError.ErrSendOnlyNumberInUse
	}
	return err
}
