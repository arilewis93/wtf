package mcpauth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	domainApp "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/app"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/web"
	"github.com/stretchr/testify/require"
)

// fixedLoginDevices answers LoginDevice with a fixed response, so qr's own
// duration formatting can be tested without a real WhatsApp login flow.
// Every other IDeviceUsecase method is unused by qr and stays unimplemented
// (embedding the nil interface).
type fixedLoginDevices struct {
	domainDevice.IDeviceUsecase
	resp domainApp.LoginResponse
}

func (f fixedLoginDevices) LoginDevice(context.Context, string) (domainApp.LoginResponse, error) {
	return f.resp, nil
}

// Regression: usecase/app.go's own response.Duration is a plain count of
// seconds stored in a time.Duration-typed field (see its doc comment) -
// evt.Timeout halved, divided by time.Second again on the way in. Calling
// .Seconds() on it (as this file's qr() used to) divides that small integer
// by 1e9 a second time, truncating a realistic 30-second window to 0: "scan
// within 0 seconds". This asserts a realistic 60-second evt.Timeout (halved
// to 30, usecase/app.go's own convention) produces a non-zero, correct
// expires_in.
func TestQRReportsTheRealExpirySecondsNotZero(t *testing.T) {
	qr := filepath.Join(t.TempDir(), "scan-qr.png")
	require.NoError(t, os.WriteFile(qr, []byte("\x89PNG fake"), 0o600))

	tl := tools{d: web.Deps{Devices: fixedLoginDevices{resp: domainApp.LoginResponse{
		ImagePath: qr,
		Code:      "1@abc,def",
		Duration:  time.Duration(30), // usecase/app.go: evt.Timeout / time.Second / 2, for a 60s evt.Timeout
	}}}}

	res, err := tl.qr(context.Background(), "d1")
	require.NoError(t, err)
	require.NotNil(t, res.StructuredContent)
	info, ok := res.StructuredContent.(map[string]any)
	require.True(t, ok, "structured content must be the info map qr() built")
	require.Equal(t, int64(30), info["expires_in"], "a realistic 60s QR window must not report expires_in: 0")
}
