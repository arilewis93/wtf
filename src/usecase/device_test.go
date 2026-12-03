package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	domainApp "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/app"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
)

func TestDeviceServiceInterface(t *testing.T) {
	var _ domainDevice.IDeviceUsecase = (*serviceDevice)(nil)
}

func TestSetDeviceWebhook_InvalidManager(t *testing.T) {
	svc := &serviceDevice{manager: nil}
	err := svc.SetDeviceWebhook(context.Background(), "test-device", "https://example.com/webhook")
	if err == nil {
		t.Fatal("expected error when manager is nil")
	}
	if err.Error() != "device manager not initialized" {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Regression: the /ui/devices/:id/qr.png poll (every 20s, app.js) used to
// call LoginDevice on every request, which disconnects the current,
// possibly mid-scan client and starts a brand-new login every time -
// interrupting whoever is partway through scanning the previously-shown
// code. CurrentLoginAttempt lets a caller resume a running, unpaired
// attempt instead of starting a fresh one.
func TestCurrentLoginAttempt(t *testing.T) {
	manager := whatsapp.NewDeviceManager(nil, nil, nil)
	inst := whatsapp.NewDeviceInstance("dev1", nil, nil)
	manager.AddDevice(inst)
	svc := &serviceDevice{manager: manager}
	ctx := context.Background()

	_, ok, err := svc.CurrentLoginAttempt(ctx, "dev1")
	if err != nil || ok {
		t.Fatalf("no attempt recorded yet: ok=%v err=%v", ok, err)
	}

	inst.SetLoginAttempt(domainApp.LoginResponse{ImagePath: "/tmp/qr.png", Code: "abc"}, time.Now().Add(time.Minute))
	resp, ok, err := svc.CurrentLoginAttempt(ctx, "dev1")
	if err != nil || !ok || resp.ImagePath != "/tmp/qr.png" {
		t.Fatalf("expected the cached attempt, got ok=%v resp=%+v err=%v", ok, resp, err)
	}

	inst.SetLoginAttempt(domainApp.LoginResponse{ImagePath: "/tmp/qr.png"}, time.Now().Add(-time.Second))
	_, ok, err = svc.CurrentLoginAttempt(ctx, "dev1")
	if err != nil || ok {
		t.Fatalf("an expired attempt must not be resumed: ok=%v err=%v", ok, err)
	}

	_, _, err = svc.CurrentLoginAttempt(ctx, "missing")
	if !errors.Is(err, pkgError.ErrDeviceNotFound) {
		t.Fatalf("expected ErrDeviceNotFound, got %v", err)
	}
}

func TestGetDeviceWebhook_InvalidManager(t *testing.T) {
	svc := &serviceDevice{manager: nil}
	_, err := svc.GetDeviceWebhook(context.Background(), "test-device")
	if err == nil {
		t.Fatal("expected error when manager is nil")
	}
	if err.Error() != "device manager not initialized" {
		t.Fatalf("unexpected error: %v", err)
	}
}
