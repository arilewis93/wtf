package usecase

import (
	"context"
	"os"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
)

// WTF: refuseSendOnly is the first line of everything that reads, or acts on a
// stored copy of, what a number has said or been sent. Without it a send-only
// number would answer with an empty list or "not found", which reads as "no
// messages".
func refuseSendOnly(ctx context.Context) error {
	if whatsapp.SendOnlyFromContext(ctx) {
		return pkgError.ErrSendOnly
	}
	return nil
}

// dropIfSendOnly deletes a file that was still downloading when its number
// was made send only, after the switch had cleared the rest.
func dropIfSendOnly(ctx context.Context, path string) error {
	err := refuseSendOnly(ctx)
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}
