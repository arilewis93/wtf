package usecase

import (
	"context"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"go.mau.fi/whatsmeow"
)

// TestRunQRLoop_KeepsAdvancingPastTheSecondRotation drives runQRLoop - the
// exact goroutine Login (above) spawns to drain its QR rotation channel -
// through four rotations, with chImage drained exactly once, as Login's own
// one-shot select does for its caller. Nothing ever drains it again for the
// rest of a real login window, which is the scenario that froze the loop
// after rotation 2: rotation 1 fills the empty buffer and gets drained here;
// rotation 2 fills it again with nobody left to read it; rotation 3's send
// used to block on that full, undrained buffer until qrCtx expired (the
// whole login window), during which SetLoginAttempt could never run again -
// so the device's recorded "current QR" froze on rotation 2's code while its
// own cleanup timer deleted that very file a few seconds later, and every
// poll for the rest of the window 404ed.
//
// This exercises the production goroutine itself, not a hand-written stand
// in for it: unlike TestCurrentLoginAttempt (device_test.go), which drives
// DeviceInstance.SetLoginAttempt directly and never touches this channel at
// all, a rotation here only ever reaches the device through runQRLoop's own
// send-then-record logic - the same function Login calls.
func TestRunQRLoop_KeepsAdvancingPastTheSecondRotation(t *testing.T) {
	tmpDir := t.TempDir()
	oldPathQrCode := config.PathQrCode
	config.PathQrCode = tmpDir
	defer func() { config.PathQrCode = oldPathQrCode }()

	svc := &serviceApp{}
	instance := whatsapp.NewDeviceInstance("qr-loop-dev", nil, nil)
	qrDeviceCtx := whatsapp.ContextWithDevice(context.Background(), instance)
	qrCtx, qrCancel := context.WithCancel(context.Background())

	ch := make(chan whatsmeow.QRChannelItem)
	chImage := make(chan loginQRImage, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		svc.runQRLoop("qr-loop-dev", instance, qrDeviceCtx, qrCtx, qrCancel, ch, chImage, time.Now().Add(time.Hour))
	}()
	defer func() {
		qrCancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runQRLoop never exited after qrCancel")
		}
	}()

	send := func(code string) {
		t.Helper()
		select {
		case ch <- whatsmeow.QRChannelItem{Event: "code", Code: code, Timeout: 2 * time.Second}:
		case <-time.After(2 * time.Second):
			t.Fatalf("rotation %q could not be delivered to the loop - it looks deadlocked on an earlier rotation's chImage send", code)
		}
	}

	waitForCode := func(code string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if resp, ok := instance.LoginAttempt(); ok && resp.Code == code {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		resp, ok := instance.LoginAttempt()
		t.Fatalf("device never recorded rotation %q as its current login attempt (last seen: %+v, ok=%v)", code, resp, ok)
	}

	// Rotation 1: fills the empty chImage buffer.
	send("rotation-1")
	waitForCode("rotation-1")

	// Simulate Login's own one-shot caller: its select drains chImage
	// exactly once, for the whole rest of the login window.
	select {
	case <-chImage:
	case <-time.After(time.Second):
		t.Fatal("the first rotation was never offered on chImage")
	}

	// Rotation 2: refills chImage. Nothing will ever drain it again - this
	// is the state that used to make rotation 3's send block forever.
	send("rotation-2")
	waitForCode("rotation-2")

	// Rotation 3: with the old blocking send, SetLoginAttempt for this
	// rotation still runs (it happens before the send), but the loop then
	// freezes trying to hand it to the already-full chImage, so rotation 4
	// below would never be received. Proving THIS rotation advanced is not
	// enough on its own; rotation 4 is the real assertion.
	send("rotation-3")
	waitForCode("rotation-3")

	// Rotation 4: only reachable if the loop looped back to read from ch
	// after rotation 3 - i.e. only if rotation 3's chImage send did not
	// block. This is exactly what deadlocked before the fix.
	send("rotation-4")
	waitForCode("rotation-4")
}
