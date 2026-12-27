package whatsapp

import (
	"context"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// HandleEvent lets the external test package drive the real event handler
// together with the real SQLite repository, which imports this package.
func HandleEvent(ctx context.Context, inst *DeviceInstance, evt any) { handler(ctx, inst, evt) }

// SwapEventLog replaces the event log and returns a function that restores it.
func SwapEventLog(l waLog.Logger) func() {
	old := log
	log = l
	return func() { log = old }
}

// ForwardMessage builds and sends evt's webhook, and waits for it.
func ForwardMessage(ctx context.Context, inst *DeviceInstance, evt *events.Message) {
	_ = forwardMessageToWebhook(ctx, inst.GetClient(), evt, nil)
}

// SwapMediaDownload replaces the download from WhatsApp for one test: get is
// given the folder to save in and returns the file it wrote.
func SwapMediaDownload(t *testing.T, get func(dir string) (string, error)) {
	old := downloadMedia
	downloadMedia = func(_ context.Context, _ *whatsmeow.Client, dir string, _ whatsmeow.DownloadableMessage) (utils.ExtractedMedia, error) {
		path, err := get(dir)
		return utils.ExtractedMedia{MediaPath: path}, err
	}
	t.Cleanup(func() { downloadMedia = old })
}
