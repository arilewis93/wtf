package utils

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/netguard"
	"github.com/stretchr/testify/require"
)

// The address comes from whoever writes the message, so it may never reach
// this machine or its network, in either mode.
func TestLinkPreviewNeverFetchesAPrivateAddress(t *testing.T) {
	saved := OutboundClient
	OutboundClient = nil // single-user mode: no guard is installed
	t.Cleanup(func() { OutboundClient = saved })
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	for _, u := range []string{srv.URL, "http://169.254.169.254/latest/meta-data/", "http://10.0.0.1/", "file:///etc/passwd"} {
		_, err := GetLinkPreview(context.Background(), u)
		require.Error(t, err, u)
	}
	_, err := GetLinkPreview(context.Background(), srv.URL)
	require.ErrorIs(t, err, netguard.ErrRefused)
	require.Zero(t, hits)
}

func TestLinkPreviewAsksOnceAndStopsWhenTold(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/slow":
			<-r.Context().Done()
		case "/huge.png": // a tiny file that claims to be 60000 x 60000
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\xea\x60\x00\x00\xea\x60\x08\x02\x00\x00\x00\x0f\xb0\xe2\x15"))
		default:
			fmt.Fprint(w, `<title>Party</title><meta property="og:image" content="/huge.png">`)
		}
	}))
	defer srv.Close()
	start := time.Now()
	_, err := fetchMetadata(context.Background(), srv.Client(), srv.URL+"/busy", 1)
	require.Error(t, err)
	require.Equal(t, 1, hits, "no second try: a message is waiting")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = fetchMetadata(ctx, srv.Client(), srv.URL+"/slow", 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)

	meta, err := fetchMetadata(context.Background(), srv.Client(), srv.URL+"/", 1)
	require.NoError(t, err)
	require.Equal(t, "Party", meta.Title)
	require.Empty(t, meta.ImageThumb)
	require.True(t, strings.HasSuffix(meta.Image, "/huge.png"))
}

func TestDecodeRefusesAnImageTooLargeToOpen(t *testing.T) {
	_, err := decodePreviewImage([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\xea\x60\x00\x00\xea\x60\x08\x02\x00\x00\x00\x0f\xb0\xe2\x15"))
	require.ErrorContains(t, err, "too large")
}
