package whatsapp

import (
	"context"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/websocket"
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

// CountAutoSyncs counts the Chatwoot history copies started during one test.
func CountAutoSyncs(t *testing.T) *int {
	n, old := new(int), triggerAutoSync
	triggerAutoSync = func(domainChatStorage.IChatStorageRepository, *whatsmeow.Client) { *n++ }
	t.Cleanup(func() { triggerAutoSync = old })
	return n
}

// SwapDeviceManager makes a new manager over repo the global one for one test,
// and reads the browser broadcasts nothing else would.
func SwapDeviceManager(t *testing.T, repo domainChatStorage.IChatStorageRepository) *DeviceManager {
	m, old := NewDeviceManager(nil, nil, repo), GetDeviceManager()
	set := func(dm *DeviceManager) {
		globalStateMu.Lock()
		deviceManager = dm
		globalStateMu.Unlock()
	}
	set(m)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-websocket.Broadcast:
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() { set(old); close(done) })
	return m
}
