package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	domainApp "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/app"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/websocket"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/validations"
	fiberUtils "github.com/gofiber/utils/v2"
	"github.com/sirupsen/logrus"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/libsignal/logger"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type serviceApp struct {
	chatStorageRepo domainChatStorage.IChatStorageRepository
	deviceManager   *whatsapp.DeviceManager
	loginLocks      sync.Map // device id -> chan struct{}, see lockLogin
}

func NewAppService(chatStorageRepo domainChatStorage.IChatStorageRepository, deviceManager *whatsapp.DeviceManager) domainApp.IAppUsecase {
	return &serviceApp{
		chatStorageRepo: chatStorageRepo,
		deviceManager:   deviceManager,
	}
}

func (service *serviceApp) Login(ctx context.Context, deviceID string) (response domainApp.LoginResponse, err error) {
	unlock, err := service.lockLogin(ctx, deviceID)
	if err != nil {
		return response, err
	}
	defer unlock()

	instance, client, err := service.ensureClient(ctx, deviceID)
	if err != nil {
		return response, err
	}

	if client.IsLoggedIn() {
		instance.UpdateStateFromClient()
		return response, pkgError.ErrAlreadyLoggedIn
	}

	// Disconnect first to ensure QR flow starts cleanly.
	client.Disconnect()
	instance.ClearPasskeyState()
	// This call is about to replace whatever login attempt was running
	// (the caller only reaches here when devices.go's qr.png route found
	// nothing resumable - see CurrentLoginAttempt), so drop it rather than
	// risk a stale attempt being served after this one fails.
	instance.ClearLoginAttempt()

	// Start every QR login on a fresh client. Disconnect emits no event, so the QR
	// channel of a previous login stays registered on the client and, once its context
	// expires, disconnects the next session right after its QR code is shown (#851).
	if client.Store.ID == nil {
		instance.SetClient(nil)
		if instance, client, err = service.ensureClient(ctx, deviceID); err != nil {
			return response, err
		}
	}

	// Use a detached context for the QR channel so the pairing session
	// survives after the HTTP response is sent. The HTTP request context
	// has a short timeout (e.g. 45s) which would cancel the QR emitter
	// and disconnect the client before the user can scan the code.
	// Total QR window: ~160s (first code 60s + five codes at 20s each).
	const qrWindow = 3 * time.Minute
	qrCtx, qrCancel := context.WithTimeout(context.Background(), qrWindow)
	// loginAttemptExpiry bounds how long a caller may resume this attempt
	// (devices.go's qr.png route, via CurrentLoginAttempt) rather than
	// starting a fresh Login - matching qrCtx's own window, so nothing is
	// ever resumed past the point this goroutine itself gives up.
	loginAttemptExpiry := time.Now().Add(qrWindow)

	chImage := make(chan loginQRImage, 1) // Buffered to prevent goroutine leak
	ch, err := client.GetQRChannel(qrCtx)
	if err != nil {
		qrCancel()
		logrus.Errorf("[LOGIN][%s] GetQRChannel failed: %v", deviceID, err)
		if errors.Is(err, whatsmeow.ErrQRStoreContainsID) {
			_ = client.Connect()
			instance.UpdateStateFromClient()
			if client.IsLoggedIn() {
				return response, pkgError.ErrAlreadyLoggedIn
			}
			return response, pkgError.ErrSessionSaved
		}
		return response, pkgError.ErrQrChannel
	}

	// WTF: the QR's location follows the device, so in multi-user mode it is
	// written under that device's media directory and served owner-checked.
	qrDeviceCtx := whatsapp.ContextWithDevice(context.Background(), instance)

	go service.runQRLoop(deviceID, instance, qrDeviceCtx, qrCtx, qrCancel, ch, chImage, loginAttemptExpiry)

	if err = client.Connect(); err != nil {
		qrCancel()
		logger.Error("Error when connect to whatsapp", err)
		return response, pkgError.ErrReconnect
	}

	instance.UpdateStateFromClient()

	// Wait for QR image with timeout to prevent hanging
	select {
	case image, ok := <-chImage:
		if !ok {
			return response, fmt.Errorf("QR channel closed without receiving image")
		}
		response.Code = image.code
		response.Duration = image.duration
		response.ImagePath = image.path
		response.ImageURL = image.url
	case <-ctx.Done():
		return response, ctx.Err()
	case <-time.After(120 * time.Second):
		return response, fmt.Errorf("timeout waiting for QR code")
	}

	return response, nil
}

// runQRLoop drains ch - the whatsmeow QR rotation channel for one Login
// call - writing each new code to disk, recording it as the device's
// resumable login attempt, and offering it to chImage for Login's own
// one-shot caller.
//
// chImage only ever has its first send read: Login's select above drains it
// exactly once, and nothing reads it again for the rest of the QR window.
// A blocking send here therefore deadlocks this loop from the second
// rotation that actually fills the buffer onward - rotation 1 fills the
// empty buffer and is drained by Login, rotation 2 fills it again with
// nobody left to drain it, and rotation 3's send then blocks until qrCtx
// expires (the whole login window), freezing SetLoginAttempt on a QR code
// whose own cleanup timer deletes the file underneath it a few seconds
// later - every poll for the rest of the window then 404s. SetLoginAttempt
// is called before the send and never depends on it, so the fix is a
// non-blocking send: a dropped rotation here is already visible to anyone
// polling via SetLoginAttempt above, which is the data that actually
// matters.
func (service *serviceApp) runQRLoop(
	deviceID string,
	instance *whatsapp.DeviceInstance,
	qrDeviceCtx context.Context,
	qrCtx context.Context,
	qrCancel context.CancelFunc,
	ch <-chan whatsmeow.QRChannelItem,
	chImage chan loginQRImage,
	loginAttemptExpiry time.Time,
) {
	defer qrCancel()
	defer close(chImage) // Ensure channel is closed when done
	for {
		var evt whatsmeow.QRChannelItem
		select {
		case item, ok := <-ch:
			if !ok {
				return
			}
			evt = item
		case <-qrCtx.Done():
			// A superseded login's channel is never closed; stop with its QR window.
			return
		}
		duration := evt.Timeout / time.Second / 2
		if evt.Event == "code" {
			qrPath, qrURL := loginQRTarget(qrDeviceCtx, fmt.Sprintf("scan-qr-%s.png", fiberUtils.UUIDv4()))
			if err := os.MkdirAll(filepath.Dir(qrPath), 0755); err != nil {
				logrus.Errorf("[LOGIN][%s] Error when create qr code directory: %v", deviceID, err)
				continue
			}
			if err := qrcode.WriteFile(evt.Code, qrcode.Medium, 512, qrPath); err != nil {
				logrus.Errorf("[LOGIN][%s] Error when write qr code to file: %v", deviceID, err)
				continue // Skip sending if QR generation failed
			}
			// Record this as the resumable attempt BEFORE trying to hand
			// it to chImage below: chImage only ever delivers its first
			// send to this call's own caller (the buffer is drained once,
			// by the select a few lines down), so later rotations within
			// this same window would otherwise be invisible to anyone
			// polling for the current attempt - exactly the QR codes a
			// person watching the screen would need next.
			instance.SetLoginAttempt(domainApp.LoginResponse{
				Code:      evt.Code,
				Duration:  duration,
				ImagePath: qrPath,
				ImageURL:  qrURL,
			}, loginAttemptExpiry)
			go func(path string, duration time.Duration) {
				time.Sleep(duration * time.Second)
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					logrus.Errorf("[LOGIN][%s] error when remove qrImage file: %v", deviceID, err)
				}
			}(qrPath, duration)
			// Non-blocking: nothing drains chImage past Login's own
			// one-shot read, so a blocking send here would freeze every
			// later rotation (and the SetLoginAttempt above with it) the
			// moment a second rotation filled the buffer. See the
			// function's own doc comment.
			select {
			case chImage <- loginQRImage{path: qrPath, url: qrURL, code: evt.Code, duration: duration}:
			default:
			}
		} else if evt.Event == whatsmeow.QRChannelEventPasskeyRequest || evt.Event == whatsmeow.QRChannelEventPasskeyResponse {
			// Passkey events are broadcast by the global event handler and served via /app/passkey endpoints.
			logrus.Infof("[LOGIN][%s] passkey pairing event: %s", deviceID, evt.Event)
		} else {
			logrus.Errorf("[LOGIN][%s] error when get qrCode %s %v", deviceID, evt.Event, evt.Error)
		}
	}
}

func (service *serviceApp) LoginWithCode(ctx context.Context, deviceID string, phoneNumber string) (loginCode string, err error) {
	if err = validations.ValidateLoginWithCode(ctx, phoneNumber); err != nil {
		logrus.Errorf("Error when validate login with code: %s", err.Error())
		return loginCode, err
	}

	unlock, err := service.lockLogin(ctx, deviceID)
	if err != nil {
		return loginCode, err
	}
	defer unlock()

	instance, client, err := service.ensureClient(ctx, deviceID)
	if err != nil {
		return loginCode, err
	}

	if client.IsLoggedIn() {
		instance.UpdateStateFromClient()
		return loginCode, pkgError.ErrAlreadyLoggedIn
	}

	// Connect before requesting pairing code.
	if !client.IsConnected() {
		if err = client.Connect(); err != nil {
			return loginCode, err
		}
	}

	logrus.Infof("[LOGIN_CODE][%s] Starting phone pairing for number: %s", deviceID, phoneNumber)
	loginCode, err = client.PairPhone(ctx, phoneNumber, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		logrus.Errorf("Error when pairing phone: %s", err.Error())
		return loginCode, err
	}

	instance.UpdateStateFromClient()
	logrus.Infof("Successfully paired phone with code: %s", loginCode)
	return loginCode, nil
}

func (service *serviceApp) PasskeyChallenge(_ context.Context, deviceID string) (response domainApp.PasskeyChallengeResponse, err error) {
	if service.deviceManager == nil {
		return response, fmt.Errorf("device manager not initialized")
	}

	instance, ok := service.deviceManager.GetDevice(deviceID)
	if !ok || instance == nil {
		return response, fmt.Errorf("device %s not found", deviceID)
	}

	challenge, code, skipHandoffUX := instance.PasskeyState()
	response.Status = "none"
	if challenge != nil {
		response.Status = "awaiting_response"
	} else if code != "" {
		response.Status = "awaiting_confirmation"
	}
	response.Challenge = challenge
	response.Code = code
	response.SkipHandoffUX = skipHandoffUX
	return response, nil
}

func (service *serviceApp) PasskeyResponse(ctx context.Context, deviceID string, assertion *types.WebAuthnResponse) error {
	if err := validations.ValidatePasskeyResponse(ctx, assertion); err != nil {
		return err
	}

	if service.deviceManager == nil {
		return fmt.Errorf("device manager not initialized")
	}

	instance, ok := service.deviceManager.GetDevice(deviceID)
	if !ok || instance == nil {
		return fmt.Errorf("device %s not found", deviceID)
	}

	client := instance.GetClient()
	if client == nil {
		return pkgError.ErrWaCLI
	}

	challenge, _, _ := instance.PasskeyState()
	if challenge == nil {
		return fmt.Errorf("no pending passkey pairing request for device %s", deviceID)
	}

	if !client.IsConnected() {
		return fmt.Errorf("device %s is not connected, restart login and retry the passkey flow", deviceID)
	}

	if err := client.SendPasskeyResponse(ctx, assertion); err != nil {
		logrus.Errorf("[PASSKEY][%s] failed to send passkey response: %v", deviceID, err)
		return err
	}

	// The PairPasskeyConfirmation event repopulates the confirmation code shortly after.
	instance.ClearPasskeyState()
	return nil
}

func (service *serviceApp) PasskeyConfirm(ctx context.Context, deviceID string) error {
	if service.deviceManager == nil {
		return fmt.Errorf("device manager not initialized")
	}

	instance, ok := service.deviceManager.GetDevice(deviceID)
	if !ok || instance == nil {
		return fmt.Errorf("device %s not found", deviceID)
	}

	client := instance.GetClient()
	if client == nil {
		return pkgError.ErrWaCLI
	}

	_, code, _ := instance.PasskeyState()
	if code == "" {
		return fmt.Errorf("no pending passkey confirmation for device %s", deviceID)
	}

	if !client.IsConnected() {
		return fmt.Errorf("device %s is not connected, restart login and retry the passkey flow", deviceID)
	}

	if err := client.SendPasskeyConfirmation(ctx); err != nil {
		logrus.Errorf("[PASSKEY][%s] failed to send passkey confirmation: %v", deviceID, err)
		return err
	}

	instance.ClearPasskeyState()
	return nil
}

func (service *serviceApp) Logout(ctx context.Context, deviceID string) error {
	if err := validations.ValidateDeviceID(ctx, deviceID); err != nil {
		return err
	}
	if service.deviceManager == nil {
		return fmt.Errorf("device manager not initialized")
	}

	if err := service.deviceManager.LogoutDeviceKeepSlot(ctx, deviceID); err != nil {
		logrus.WithError(err).Warnf("[LOGOUT][%s] logout completed with warnings", deviceID)
		return err
	}

	// Broadcast the logout so the UI can refresh without manual polling. The slot is
	// kept, so the device stays listed (disconnected) and can be re-paired by id.
	var devices []domainApp.DevicesResponse
	if list, err := service.FetchDevices(ctx); err == nil {
		devices = list
	} else {
		logrus.WithError(err).Warn("[LOGOUT] failed to fetch devices after logout")
	}

	websocket.Broadcast <- websocket.BroadcastMessage{
		Code:    "DEVICE_LOGGED_OUT",
		Message: fmt.Sprintf("Device %s logged out (slot kept)", deviceID),
		Result: map[string]any{
			"device_id": deviceID,
			"devices":   devices,
		},
	}

	return nil
}

func (service *serviceApp) Reconnect(_ context.Context, deviceID string) (err error) {
	instance, client, err := service.ensureClient(context.Background(), deviceID)
	if err != nil {
		return err
	}

	if client.Store == nil || client.Store.ID == nil {
		return fmt.Errorf("device %s is not logged in (session deleted)", deviceID)
	}

	client.Disconnect()
	err = client.Connect()
	instance.UpdateStateFromClient()
	if err != nil {
		logrus.Errorf("[RECONNECT][%s] Reconnect failed: %v", deviceID, err)
	}
	return err
}

func (service *serviceApp) Status(_ context.Context, deviceID string) (bool, bool, error) {
	if service.deviceManager == nil {
		return false, false, fmt.Errorf("device manager not initialized")
	}

	instance, ok := service.deviceManager.GetDevice(deviceID)
	if !ok || instance == nil {
		return false, false, fmt.Errorf("device %s not found", deviceID)
	}

	instance.UpdateStateFromClient()
	client := instance.GetClient()
	if client == nil {
		return false, false, nil
	}

	if client.Store == nil || client.Store.ID == nil {
		return false, false, nil
	}

	return client.IsConnected(), client.IsLoggedIn(), nil
}

func (service *serviceApp) FirstDevice(ctx context.Context) (response domainApp.DevicesResponse, err error) {
	devices, err := service.FetchDevices(ctx)
	if err != nil {
		return response, err
	}
	if len(devices) == 0 {
		return response, fmt.Errorf("no devices available")
	}
	return devices[0], nil
}

func (service *serviceApp) FetchDevices(_ context.Context) (response []domainApp.DevicesResponse, err error) {
	if service.deviceManager == nil {
		return response, fmt.Errorf("device manager not initialized")
	}

	for _, inst := range service.deviceManager.ListDevices() {
		inst.UpdateStateFromClient()
		name := inst.DisplayName()
		if name == "" {
			name = inst.PhoneNumber()
		}

		response = append(response, domainApp.DevicesResponse{
			Name:   name,
			Device: inst.ID(),
			JID:    inst.JID(),
		})
	}

	return response, nil
}

func (service *serviceApp) ensureClient(ctx context.Context, deviceID string) (*whatsapp.DeviceInstance, *whatsmeow.Client, error) {
	if deviceID == "" {
		return nil, nil, fmt.Errorf("device id is required")
	}

	if service.deviceManager == nil {
		return nil, nil, fmt.Errorf("device manager not initialized")
	}

	instance, err := service.deviceManager.EnsureClient(ctx, deviceID)
	if err != nil {
		return nil, nil, err
	}

	client := instance.GetClient()
	if client == nil {
		return instance, nil, pkgError.ErrWaCLI
	}

	return instance, client, nil
}

// lockLogin serializes login flows per device. Login swaps an unpaired device's
// client, which must not happen while an overlapping login is still using it.
func (service *serviceApp) lockLogin(ctx context.Context, deviceID string) (unlock func(), err error) {
	value, _ := service.loginLocks.LoadOrStore(deviceID, make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// select picks randomly when both cases are ready; don't run a cancelled request.
	if err := ctx.Err(); err != nil {
		<-lock
		return nil, err
	}
	return func() { <-lock }, nil
}
