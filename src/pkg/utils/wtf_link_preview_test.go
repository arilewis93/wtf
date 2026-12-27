package utils

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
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
	require.EqualValues(t, 1, hits.Load(), "no second try: a message is waiting")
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
	err := readPreviewPicture(t.Context(), []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\xea\x60\x00\x00\xea\x60\x08\x02\x00\x00\x00\x0f\xb0\xe2\x15"), &Metadata{})
	require.ErrorContains(t, err, "too large")
}

// A preview picture ends up a few hundred pixels wide, but opening it first
// takes eight bytes a pixel, so its size and how many are open are both bounded.
func TestPreviewPicturesAreSmallAndFewAtATime(t *testing.T) {
	require.LessOrEqual(t, previewImageMaxPixels, 5_000_000)
	require.Equal(t, 2, cap(previewSlots))
	var pic bytes.Buffer
	require.NoError(t, png.Encode(&pic, image.NewGray(image.Rect(0, 0, 100, 100))))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pic.Bytes())
			return
		}
		fmt.Fprint(w, `<title>Party</title><meta property="og:image" content="/a.png">`)
	}))
	defer srv.Close()
	// Both places taken: a card gives up in time, and /send/link waits its turn.
	previewSlots <- struct{}{}
	previewSlots <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := fetchMetadata(ctx, srv.Client(), srv.URL, 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	saved := OutboundClient
	OutboundClient = func(time.Duration) *http.Client { return srv.Client() }
	t.Cleanup(func() { OutboundClient = saved })
	done := make(chan Metadata, 1)
	go func() {
		meta, _ := GetMetaDataFromURL(srv.URL)
		done <- meta
	}()
	select {
	case <-done:
		t.Fatal("/send/link opened a page outside the limit")
	case <-time.After(150 * time.Millisecond):
	}
	<-previewSlots
	meta := <-done
	require.Equal(t, "Party", meta.Title)
	require.NotEmpty(t, meta.ImageThumb)
	<-previewSlots
	require.Empty(t, previewSlots, "every place is given back")
}
