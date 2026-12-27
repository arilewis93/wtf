package usecase

import (
	"context"
	"os"
	"strings"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/sirupsen/logrus"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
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

// originalSender says who wrote a message being reacted to or deleted, as
// whatsmeow wants it: the empty JID for the number's own. The stored copy
// knows, else given (the caller's word). With neither, an ordinary number
// assumes its own, as upstream does. A send-only number never has a copy, so
// the assumption would report success for a received message with nothing done:
// it goes only by what it sent itself, and refuses the rest.
func originalSender(ctx context.Context, client *whatsmeow.Client, repo domainChatStorage.IChatStorageRepository, messageID, given string) (types.JID, error) {
	message, err := scopedMessageLookup(ctx, repo, messageID)
	if err != nil {
		logrus.Warnf("Failed to look up message %s: %v", messageID, err)
	}
	if message != nil {
		if message.IsFromMe || message.Sender == "" {
			return types.EmptyJID, nil
		}
		sender, parseErr := utils.ParseJID(message.Sender)
		if parseErr != nil {
			logrus.Warnf("Failed to parse sender JID '%s': %v", message.Sender, parseErr)
			return types.EmptyJID, nil
		}
		return sender, nil
	}
	if given = strings.TrimSpace(given); given != "" {
		sender, parseErr := utils.ParseJID(strings.TrimPrefix(given, "+"))
		if parseErr != nil || sender.User == "" || (sender.Server != types.DefaultUserServer && sender.Server != types.HiddenUserServer) {
			return types.EmptyJID, pkgError.ValidationError("sender must be the phone number or JID of the person who sent the message")
		}
		if client.Store != nil && ((client.Store.ID != nil && sender.User == client.Store.ID.User) || sender.User == client.Store.LID.User) {
			return types.EmptyJID, nil
		}
		return sender, nil
	}
	inst, ok := whatsapp.DeviceFromContext(ctx)
	if !ok || !whatsapp.SendOnly(inst) {
		return types.EmptyJID, nil
	}
	mine, err := repo.MessageWasSent(messageID, inst.ID(), inst.JID())
	if err != nil {
		return types.EmptyJID, err
	}
	if !mine {
		return types.EmptyJID, pkgError.ErrSendOnlyWhoseMessage
	}
	return types.EmptyJID, nil
}

// recordSent keeps the id of what a send-only number just sent, so that the
// number can delete it or react to it. Nothing else of the message is kept.
func recordSent(ctx context.Context, repo domainChatStorage.IChatStorageRepository, messageID string) {
	inst, ok := whatsapp.DeviceFromContext(ctx)
	if !ok {
		return
	}
	key := inst.JID()
	if key == "" {
		key = inst.ID()
	}
	if err := repo.RecordSentID(key, messageID); err != nil {
		logrus.Warnf("Failed to record the id of sent message %s: %v", messageID, err)
	}
}

// extractMedia downloads a file from WhatsApp; tests replace it.
var extractMedia = utils.ExtractMedia

// dropIfSendOnly deletes a file that was still downloading when its number
// was made send only, after the switch had cleared the rest.
func dropIfSendOnly(ctx context.Context, path string) error {
	err := refuseSendOnly(ctx)
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}
