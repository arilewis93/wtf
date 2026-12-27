package device

import (
	"context"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/app"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
)

// IDeviceUsecase defines device lifecycle operations.
type IDeviceUsecase interface {
	ListDevices(ctx context.Context) ([]Device, error)
	GetDevice(ctx context.Context, deviceID string) (*Device, error)
	// AddDevice creates a new device. A non-nil webhook applies the full device-specific
	// webhook configuration (url, secret, events, insecure_skip_verify) at creation time.
	AddDevice(ctx context.Context, deviceID string, webhook *chatstorage.DeviceWebhookConfig) (*Device, error)
	// WTF: RemoveDevice and LogoutDevice say whether WhatsApp confirmed the
	// logout. When it did not, the clean-up here is done all the same, and the
	// phone may still list this server under Linked devices.
	RemoveDevice(ctx context.Context, deviceID string) (loggedOut bool, err error)
	LoginDevice(ctx context.Context, deviceID string) (app.LoginResponse, error)
	// CurrentLoginAttempt reports deviceID's currently running, unpaired QR
	// login attempt (ok is false once it is paired, expired, or never
	// started) without starting a new one - unlike LoginDevice, which
	// always starts (or restarts) a login. A caller polling for a QR image
	// resumes the running attempt via this instead of calling LoginDevice
	// again on every poll, which would disconnect a client mid-scan and
	// interrupt it with a different code.
	CurrentLoginAttempt(ctx context.Context, deviceID string) (app.LoginResponse, bool, error)
	LoginDeviceWithCode(ctx context.Context, deviceID string, phone string) (string, error)
	LogoutDevice(ctx context.Context, deviceID string) (loggedOut bool, err error)
	ReconnectDevice(ctx context.Context, deviceID string) error
	GetStatus(ctx context.Context, deviceID string) (isConnected bool, isLoggedIn bool, err error)
	// WTF: SetSendOnly turns "send only" on (deleting what is stored for the
	// number, once confirmed) or off.
	SetSendOnly(ctx context.Context, deviceID string, change SendOnlyChange) error
	// SetDeviceWebhook sets the webhook URL for a specific device.
	SetDeviceWebhook(ctx context.Context, deviceID string, webhookURL string) error
	// GetDeviceWebhook retrieves the webhook URL for a specific device.
	GetDeviceWebhook(ctx context.Context, deviceID string) (string, error)
	// SetDeviceWebhookConfig sets the complete webhook configuration for a specific device.
	SetDeviceWebhookConfig(ctx context.Context, deviceID string, config *chatstorage.DeviceWebhookConfig) error
	// GetDeviceWebhookConfig retrieves the complete webhook configuration for a specific device.
	GetDeviceWebhookConfig(ctx context.Context, deviceID string) (*chatstorage.DeviceWebhookConfig, error)
}
