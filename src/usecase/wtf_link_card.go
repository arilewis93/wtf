package usecase

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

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

const (
	linkTextMax  = 64 << 10 // no card for a longer text
	linkMax      = 2048
	linkTrailers = ".,;:!?'*_~…»"
)

var linkClosers = map[rune]string{')': "(", ']': "[", '}': "{"}

// firstLink finds the first web address in text, as WhatsApp would underline
// it: without the punctuation that follows it in a sentence. The text is the
// caller's, so this takes one pass whatever it holds.
func firstLink(text string) string {
	if len(text) > linkTextMax {
		return ""
	}
	for _, m := range linkRe.FindAllStringSubmatch(text, -1) {
		link := m[1]
		if len(link) > linkMax {
			// Only what follows the address may be cut off, never a part of it.
			if strings.Trim(link[linkMax:], linkTrailers+")]}") != "" {
				continue
			}
			link = link[:linkMax]
		}
		link = trimLinkEnd(link)
		if _, host, _ := strings.Cut(strings.ToLower(link), "://"); host != "" || strings.HasPrefix(strings.ToLower(link), "www.") {
			return link
		}
	}
	return ""
}

// trimLinkEnd drops punctuation from the end, and brackets the link did not open.
func trimLinkEnd(link string) string {
	extra := map[rune]int{} // closing brackets with no opening one
	for shut, open := range linkClosers {
		extra[shut] = strings.Count(link, string(shut)) - strings.Count(link, open)
	}
	for link != "" {
		r, size := utf8.DecodeLastRuneInString(link)
		if extra[r] > 0 {
			extra[r]--
		} else if !strings.ContainsRune(linkTrailers, r) || r == utf8.RuneError {
			break
		}
		link = link[:len(link)-size]
	}
	return link
}
