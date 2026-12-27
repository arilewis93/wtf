package usecase

import (
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainSend "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/send"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestFirstLinkInText(t *testing.T) {
	for text, want := range map[string]string{
		"https://joynus.app/e/1":                        "https://joynus.app/e/1",
		"See you there: https://joynus.app/e/1?a=b&c=d": "https://joynus.app/e/1?a=b&c=d",
		"Come (https://joynus.app/e/1), please.":        "https://joynus.app/e/1",
		"One https://a.example! Two https://b.example":  "https://a.example",
		"wiki https://a.example/x_(y) ok":               "https://a.example/x_(y)",
		"בואו https://joynus.app/e/1.\nתודה":            "https://joynus.app/e/1",
		"HTTPS://A.EXAMPLE/X":                           "HTTPS://A.EXAMPLE/X",
		"go to www.a.example today":                     "www.a.example",
		"no link here":                                  "",
		"mail me@www.example or ftp://a.example":        "",
		"https://":                                      "",
	} {
		require.Equal(t, want, firstLink(text), text)
	}
}

// The text is the caller's, so looking through it must stay cheap whatever it is.
func TestFindingTheLinkIsQuickAndBounded(t *testing.T) {
	const page = "https://a.example/"
	long := page + strings.Repeat("x", 2048-len(page))
	for name, c := range map[string]struct{ text, want string }{
		"closers":           {page + strings.Repeat(")", 60_000), page},
		"mixed":             {page + strings.Repeat(").", 30_000), page},
		"nested":            {page + strings.Repeat("(", 30_000) + strings.Repeat(")", 30_000), ""},
		"as long as it may": {long, long},
		"too long a link":   {long + "x", ""},
		"cut at a dot":      {long[:2047] + ".php", ""},
		"next one":          {long + "x " + page, page},
		"cut in a letter":   {long[:2047] + "é", ""},
		"64 KB":             {strings.Repeat("a ", 32<<10-len(page)/2) + page, page},
		"over 64 KB":        {page + strings.Repeat(" a", 32<<10), ""},
		"a megabyte":        {page + strings.Repeat(")", 1<<20), ""},
	} {
		start := time.Now()
		require.Equal(t, c.want, firstLink(c.text), name)
		require.Less(t, time.Since(start), 200*time.Millisecond, name)
	}
}

// A one-number key's sends mention nobody, though the text holds a number.
func TestMentionsOffLeavesTheTextAlone(t *testing.T) {
	jid := types.NewJID("27825550100", types.DefaultUserServer)
	inst := whatsapp.NewDeviceInstance("d_1", whatsmeow.NewClient(&store.Device{ID: &jid}, nil), nil)
	ctx := domainSend.WithoutMentions(whatsapp.ContextWithDevice(context.Background(), inst))
	require.Empty(t, serviceSend{}.resolveMentions(ctx, "hi @27825550199", []string{"27825550198"}, jid))
}

func cardFixture(t *testing.T, fetch func(context.Context, string) (utils.Metadata, error)) (*serviceSend, func() *waE2E.Message) {
	t.Helper()
	savedFetch, savedWait := fetchLinkPreview, linkCardWait
	t.Cleanup(func() { fetchLinkPreview, linkCardWait = savedFetch, savedWait })
	fetchLinkPreview = fetch
	repo, m, ctx := sendOnlyFixture(t)
	require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{})) // nothing but the id to store
	cardCtx = ctx
	var sent *waE2E.Message
	s := &serviceSend{chatStorageRepo: repo, sendMessageFn: func(_ context.Context, _ *whatsmeow.Client, _ types.JID, m *waE2E.Message) (whatsmeow.SendResponse, error) {
		sent = m
		return whatsmeow.SendResponse{ID: "M1", Timestamp: time.Now()}, nil
	}}
	return s, func() *waE2E.Message { return sent }
}

var cardCtx context.Context

const cardText = "You're invited!\n\nhttps://joynus.app/e/1 (reply 1 to come)"

func sendCard(t *testing.T, s *serviceSend, want bool) domainSend.GenericResponse {
	t.Helper()
	timer := 86400
	req := domainSend.MessageRequest{Message: cardText, LinkPreview: want}
	req.Phone, req.Duration = "27825550199@s.whatsapp.net", &timer
	client := whatsmeow.NewClient(&store.Device{}, nil)
	resp, err := s.sendText(cardCtx, client, types.NewJID("27825550199", types.DefaultUserServer), req)
	require.NoError(t, err)
	require.Equal(t, "M1", resp.MessageID)
	return resp
}

func TestATextGetsACardWhenAskedFor(t *testing.T) {
	var asked []string
	s, sent := cardFixture(t, func(_ context.Context, link string) (utils.Metadata, error) {
		asked = append(asked, link)
		return utils.Metadata{Title: "Party", Description: "Saturday", JPEGThumb: []byte{1}, ImageThumb: []byte{2}}, nil
	})
	sendCard(t, s, false)
	require.Empty(t, asked, "only on request")
	require.Empty(t, sent().GetExtendedTextMessage().GetTitle())
	plain := sent().GetExtendedTextMessage()

	sendCard(t, s, true)
	got := sent().GetExtendedTextMessage()
	require.Equal(t, []string{"https://joynus.app/e/1"}, asked)
	require.Equal(t, cardText, got.GetText(), "the text is not touched")
	require.Equal(t, []any{"Party", "Saturday", "https://joynus.app/e/1", []byte{1}},
		[]any{got.GetTitle(), got.GetDescription(), got.GetMatchedText(), got.GetJPEGThumbnail()})
	require.Equal(t, plain.GetContextInfo().String(), got.GetContextInfo().String(), "timer, mentions and reply are left alone")
	require.EqualValues(t, 86400, got.GetContextInfo().GetExpiration())
}

func TestACardNeverFailsOrDelaysTheMessage(t *testing.T) {
	for name, fetch := range map[string]func(context.Context, string) (utils.Metadata, error){
		"refused": func(context.Context, string) (utils.Metadata, error) {
			return utils.Metadata{}, errors.New("private address")
		},
		"empty":  func(context.Context, string) (utils.Metadata, error) { return utils.Metadata{}, nil },
		"panics": func(context.Context, string) (utils.Metadata, error) { panic("bad image") },
		"slow, and deaf to being told to stop": func(context.Context, string) (utils.Metadata, error) {
			time.Sleep(3 * time.Second)
			return utils.Metadata{Title: "Late"}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, sent := cardFixture(t, fetch)
			linkCardWait = 50 * time.Millisecond
			start := time.Now()
			sendCard(t, s, true)
			require.Less(t, time.Since(start), 2*time.Second)
			require.Equal(t, cardText, sent().GetExtendedTextMessage().GetText())
			require.Nil(t, sent().GetExtendedTextMessage().Title)
			require.Nil(t, sent().GetExtendedTextMessage().MatchedText)
		})
	}
}

// Many invitations at once must not open many pictures at once.
func TestOnlyAFewCardsAreMadeAtOnce(t *testing.T) {
	var mu sync.Mutex
	now, most := 0, 0
	cardFixture(t, func(_ context.Context, _ string) (utils.Metadata, error) {
		mu.Lock()
		now++
		most = max(most, now)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		now--
		mu.Unlock()
		return utils.Metadata{Title: "Party"}, nil
	})
	linkCardWait = 5 * time.Second
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			msg := &waE2E.ExtendedTextMessage{Text: proto.String(cardText)}
			addLinkCard(context.Background(), nil, types.JID{}, msg)
			assert.Equal(t, "Party", msg.GetTitle())
		})
	}
	wg.Wait()
	require.LessOrEqual(t, most, cap(linkCardSlots))
	require.Greater(t, most, 1)
}

// The preview limits are for thumbnails. A photo somebody sends is opened
// whatever its size: this one has 12 megapixels, as phones take them.
func TestAPhonePhotoIsNotHeldToThePreviewLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "photo.jpg")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, jpeg.Encode(f, image.NewGray(image.Rect(0, 0, 4032, 3024)), nil))
	require.NoError(t, f.Close())
	useSendFolder(t)
	for hd, width := range map[bool]int{false: 4032, true: 2560} {
		made, err := prepareImageFiles(t.Context(), path, "photo.jpg", false, hd)
		require.NoError(t, err)
		require.Equal(t, width, pictureSize(t, made.image).X)
	}
}
