package whatsapp

import (
	"context"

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
