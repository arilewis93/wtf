package usecase

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// linkCardWait is the longest a message waits for its preview card, everything
// included: the page, its picture and handing that picture to WhatsApp.
var linkCardWait = 4 * time.Second

// linkCardSlots is how many cards are made at once: opening a picture takes a
// lot of memory. Waiting for a turn counts toward linkCardWait.
var linkCardSlots = make(chan struct{}, 4)

var fetchLinkPreview = utils.GetLinkPreview // replaced in tests

// addLinkCard gives msg a preview card for the first link in its text. The
// text and everything else about the message stay as they are. It never fails:
// with no link, or no card in time, the message goes out without one.
func addLinkCard(ctx context.Context, client *whatsmeow.Client, recipient types.JID, msg *waE2E.ExtendedTextMessage) {
	text := msg.GetText()
	link := firstLink(text)
	if link == "" {
		return
	}
	address := link
	if !strings.Contains(link, "://") {
		address = "https://" + link
	}
	ctx, cancel := context.WithTimeout(ctx, linkCardWait)
	defer cancel()
	// On its own goroutine: a fetch or a decode that ignores the deadline must
	// not hold the message up, nor a broken picture take the server down.
	fetch, done := fetchLinkPreview, make(chan *waE2E.ExtendedTextMessage, 1)
	go func() {
		select {
		case linkCardSlots <- struct{}{}:
			defer func() { <-linkCardSlots }()
		case <-ctx.Done():
			return
		}
		var card *waE2E.ExtendedTextMessage
		defer func() {
			if r := recover(); r != nil {
				logrus.Warnf("[WTF] link preview failed: %v", r)
				card = nil
			}
			done <- card
		}()
		meta, err := fetch(ctx, address)
		if err != nil {
			logrus.Debugf("[WTF] no link preview: %v", err)
			return
		}
		if strings.TrimSpace(meta.Title) == "" && len(meta.JPEGThumb) == 0 {
			return // nothing to show
		}
		card = linkPreviewMessage(ctx, client, recipient, text, link, meta).GetExtendedTextMessage()
	}()
	select {
	case card := <-done:
		if card == nil {
			return
		}
		msg.Title, msg.Description, msg.MatchedText = card.Title, card.Description, card.MatchedText
		msg.JPEGThumbnail, msg.ThumbnailDirectPath = card.JPEGThumbnail, card.ThumbnailDirectPath
		msg.ThumbnailSHA256, msg.ThumbnailEncSHA256 = card.ThumbnailSHA256, card.ThumbnailEncSHA256
		msg.MediaKey, msg.MediaKeyTimestamp = card.MediaKey, card.MediaKeyTimestamp
		msg.ThumbnailHeight, msg.ThumbnailWidth = card.ThumbnailHeight, card.ThumbnailWidth
	case <-ctx.Done():
	}
}

var linkRe = regexp.MustCompile(`(?i)(?:^|[^\w@.])((?:https?://|www\.)[^\s<>"“”]+)`)

// firstLink finds the first web address in text, as WhatsApp would underline
// it: without the punctuation that follows it in a sentence.
func firstLink(text string) string {
	for _, m := range linkRe.FindAllStringSubmatch(text, -1) {
		link := m[1]
		for link != "" {
			trimmed := strings.TrimRight(link, ".,;:!?'*_~…»")
			for open, shut := range map[string]string{"(": ")", "[": "]", "{": "}"} {
				if strings.HasSuffix(trimmed, shut) && strings.Count(trimmed, shut) > strings.Count(trimmed, open) {
					trimmed = strings.TrimSuffix(trimmed, shut)
				}
			}
			if trimmed == link {
				break
			}
			link = trimmed
		}
		if _, host, _ := strings.Cut(strings.ToLower(link), "://"); host != "" || strings.HasPrefix(strings.ToLower(link), "www.") {
			return link
		}
	}
	return ""
}
