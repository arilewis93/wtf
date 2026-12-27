package utils

import (
	"context"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/netguard"
)

const (
	linkPreviewTimeout   = 5 * time.Second
	linkPreviewRedirects = 5
	linkPreviewMaxBody   = 5 << 20 // the page, and its picture, each
)

// GetLinkPreview fetches what a link's preview card shows, for a message that
// is waiting to go out: one try, small limits, and it stops when ctx ends. The
// link comes from the message's author, so it always goes through netguard,
// which refuses private addresses, in single-user mode too.
func GetLinkPreview(ctx context.Context, link string) (Metadata, error) {
	client := netguard.NewClient(netguard.Options{
		Timeout: linkPreviewTimeout, MaxRedirects: linkPreviewRedirects, MaxBody: linkPreviewMaxBody,
	})
	return fetchMetadata(ctx, client, link, 1)
}
