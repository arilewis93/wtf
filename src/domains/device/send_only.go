package device

import (
	"context"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
)

// SendOnlyChange turns "send only" on or off for a number.
type SendOnlyChange struct {
	On bool
	// ConfirmDelete says the caller knows that turning it on deletes what is
	// stored for the number. Without it, a number with something stored is
	// left as it was and the call answers ErrSendOnlyConfirmDelete.
	ConfirmDelete bool
	// Scope and MediaStored are for the multi-user layer, which knows whose
	// each number is, was, and where its media is. Not for callers.
	Scope       chatstorage.SendOnlyScope
	MediaStored bool
}

// AddSendOnly is AddDevice, with send only already in force when it returns:
// nothing can be linked to the slot before its caller has the id. If the
// setting cannot be saved the slot is removed again.
func AddSendOnly(ctx context.Context, svc IDeviceUsecase, deviceID string, webhook *chatstorage.DeviceWebhookConfig) (*Device, error) {
	dev, err := svc.AddDevice(ctx, deviceID, webhook)
	if err != nil {
		return nil, err
	}
	if err := svc.SetSendOnly(ctx, dev.ID, SendOnlyChange{On: true}); err != nil {
		_, _ = svc.RemoveDevice(context.WithoutCancel(ctx), dev.ID)
		return nil, err
	}
	dev.SendOnly = true
	return dev, nil
}
