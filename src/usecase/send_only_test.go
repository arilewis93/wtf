package usecase

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	domainChat "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chat"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainMessage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/message"
	domainNewsletter "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/newsletter"
	domainSend "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/send"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const sendOnlyFriend = "27839990000@s.whatsapp.net"

// sendOnlyFixture is one slot over the real repository, paired as a number.
func sendOnlyFixture(t *testing.T) (domainChatStorage.IChatStorageRepository, *whatsapp.DeviceManager, context.Context) {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := chatstorage.NewStorageRepository(db)
	require.NoError(t, repo.InitializeSchema())
	jid := types.NewADJID("27820000001", 0, 3)
	inst := whatsapp.NewDeviceInstance("d_1", &whatsmeow.Client{Store: &waStore.Device{ID: &jid}}, repo)
	require.NoError(t, repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_1", JID: inst.JID()}))
	m := whatsapp.NewDeviceManager(nil, nil, repo)
	m.AddDevice(inst)
	return repo, m, whatsapp.ContextWithDevice(context.Background(), inst)
}

// orPanic returns what read refused with; without a live connection upstream
// refuses by panicking.
func orPanic(read func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%v", p)
		}
	}()
	return read()
}

// Every read of what a number has said or been sent answers a send-only number
// with one reason, never an empty list or "not found".
func TestReadsRefuseASendOnlyNumber(t *testing.T) {
	repo, m, ctx := sendOnlyFixture(t)
	chat, msg := NewChatService(repo), NewMessageService(repo)
	news := NewNewsletterService()
	send := &serviceSend{chatStorageRepo: repo}
	sched := NewScheduleService(repo, send, m, t.TempDir())
	reads := map[string]func() error{
		"chats": func() error { _, err := chat.ListChats(ctx, domainChat.ListChatsRequest{Limit: 10}); return err },
		"messages": func() error {
			_, err := chat.GetChatMessages(ctx, domainChat.GetChatMessagesRequest{ChatJID: sendOnlyFriend, Limit: 10})
			return err
		},
		"history": func() error {
			_, err := chat.RequestChatHistory(ctx, domainChat.RequestChatHistoryRequest{ChatJID: sendOnlyFriend, Count: 10})
			return err
		},
		"media": func() error {
			_, err := msg.DownloadMedia(ctx, domainMessage.DownloadMediaRequest{MessageID: "m1", Phone: sendOnlyFriend})
			return err
		},
		"played": func() error {
			_, err := msg.MarkAsPlayed(ctx, domainMessage.MarkAsPlayedRequest{MessageID: "m1", Phone: sendOnlyFriend})
			return err
		},
		"read in a group": func() error {
			group := serviceMessage{chatStorageRepo: repo, validateJIDFn: func(*whatsmeow.Client, string) (types.JID, error) {
				return types.NewJID("120363000000000000", types.GroupServer), nil
			}}
			_, err := group.MarkAsRead(ctx, domainMessage.MarkAsReadRequest{MessageID: "m1", Phone: "120363000000000000@g.us"})
			return err
		},
		"forward": func() error {
			_, err := send.SendForward(ctx, domainSend.ForwardRequest{MessageID: "m1", Phone: sendOnlyFriend})
			return err
		},
		"scheduled forward": func() error {
			return sched.validateScheduledForward(ctx, domainSend.ForwardRequest{MessageID: "m1", Phone: sendOnlyFriend})
		},
		"newsletter messages": func() error { _, err := news.GetMessages(ctx, domainNewsletter.GetMessagesRequest{}); return err },
		"newsletter media":    func() error { _, err := news.DownloadMedia(ctx, domainNewsletter.DownloadMediaRequest{}); return err },
	}
	for name, read := range reads {
		require.NotErrorIs(t, orPanic(read), pkgError.ErrSendOnly, "%s: a normal number must not be refused", name)
	}
	require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	for name, read := range reads {
		require.ErrorIs(t, orPanic(read), pkgError.ErrSendOnly, name)
	}
	require.Equal(t, 409, pkgError.ErrSendOnly.StatusCode())
	require.Equal(t, "SEND_ONLY", pkgError.ErrSendOnly.ErrCode())
}

// Sending leans on storage for the disappearing timer, the reply quote and the
// local copy of an edit. A send-only number has none of them, and still sends.
func TestSendingWithoutStorageDegradesQuietly(t *testing.T) {
	repo, m, ctx := sendOnlyFixture(t)
	require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	half := filepath.Join(t.TempDir(), "late.jpg")
	require.NoError(t, os.WriteFile(half, []byte("x"), 0600))
	require.ErrorIs(t, dropIfSendOnly(ctx, half), pkgError.ErrSendOnly)
	require.NoFileExists(t, half)
	send := &serviceSend{chatStorageRepo: repo}

	require.Zero(t, send.getDefaultEphemeralExpiration(ctx, sendOnlyFriend))
	reply := "m1"
	require.Nil(t, send.mergeReplyContext(ctx, nil, &reply))

	to := types.NewJID("27839990000", types.DefaultUserServer)
	require.NoError(t, send.persistSentPollDefinition(ctx, to, "p1", domainSend.PollRequest{Question: "q", Options: []string{"a", "b"}, MaxAnswer: 1}))

	msg := serviceMessage{chatStorageRepo: repo}
	require.NoError(t, msg.updateStoredMessage(ctx, whatsapp.ClientFromContext(ctx), "m1", to, "edited", "e1", time.Now()))
	require.NoError(t, msg.deleteStoredMessage(ctx, whatsapp.ClientFromContext(ctx), "m1", sendOnlyFriend))
	n, err := repo.CountDeviceContent("d_1", domainChatStorage.SendOnlyScope{})
	require.NoError(t, err)
	require.Zero(t, n)
}

// A message a send-only number did not send itself may be anybody's: assuming
// it is the number's own would answer "done" with nothing done.
func TestActingOnAMessageNeedsItsSenderForASendOnlyNumber(t *testing.T) {
	repo, m, ctx := sendOnlyFixture(t)
	now := time.Now()
	for id, mine := range map[string]bool{"old-own": true, "old-received": false} {
		require.NoError(t, repo.StoreMessage(&domainChatStorage.Message{ID: id, ChatJID: sendOnlyFriend, DeviceID: "27820000001@s.whatsapp.net",
			Sender: sendOnlyFriend, Content: "x", IsFromMe: mine, Timestamp: now.Add(-time.Hour)}))
	}
	require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	send := serviceSend{chatStorageRepo: repo, sendMessageFn: func(context.Context, *whatsmeow.Client, types.JID, *waE2E.Message) (whatsmeow.SendResponse, error) {
		return whatsmeow.SendResponse{ID: "just-sent", Timestamp: now}, nil
	}}
	_, err := send.wrapSendMessage(ctx, nil, types.NewJID("27839990000", types.DefaultUserServer), &waE2E.Message{Conversation: proto.String("hi")}, "hi")
	require.NoError(t, err)

	group := types.NewJID("120363000000000000", types.GroupServer)
	var sent *waE2E.Message
	msg := serviceMessage{chatStorageRepo: repo,
		validateJIDFn: func(_ *whatsmeow.Client, jid string) (types.JID, error) { return utils.ParseJID(jid) },
		sendMessageFn: func(_ context.Context, _ *whatsmeow.Client, _ types.JID, m *waE2E.Message) (whatsmeow.SendResponse, error) {
			sent = m
			return whatsmeow.SendResponse{ID: "action"}, nil
		}}
	revoke := func(id, chat, sender string) (*waCommon.MessageKey, error) {
		sent = nil
		_, err := msg.RevokeMessage(ctx, domainMessage.RevokeRequest{MessageID: id, Phone: chat, Sender: sender})
		return sent.GetProtocolMessage().GetKey(), err
	}
	react := func(id, chat, sender string) (*waCommon.MessageKey, error) {
		sent = nil
		_, err := msg.ReactMessage(ctx, domainMessage.ReactionRequest{MessageID: id, Phone: chat, Emoji: "\U0001F44D", Sender: sender})
		return sent.GetReactionMessage().GetKey(), err
	}
	for name, act := range map[string]func(id, chat, sender string) (*waCommon.MessageKey, error){"revoke": revoke, "react": react} {
		for _, id := range []string{"just-sent", "old-own"} {
			key, err := act(id, sendOnlyFriend, "")
			require.NoError(t, err, "%s %s", name, id)
			require.True(t, key.GetFromMe())
		}
		for _, id := range []string{"old-received", "never-heard-of"} {
			_, err := act(id, sendOnlyFriend, "")
			require.ErrorIs(t, err, pkgError.ErrSendOnlyWhoseMessage, "%s %s", name, id)
			require.Nil(t, sent, "%s %s went out", name, id)
		}
		key, err := act("theirs", group.String(), "+27839990000")
		require.NoError(t, err, name)
		require.False(t, key.GetFromMe())
		require.Equal(t, sendOnlyFriend, key.GetParticipant())
		key, err = act("mine", group.String(), "27820000001")
		require.NoError(t, err, name)
		require.True(t, key.GetFromMe())
		_, err = act("theirs", group.String(), "120363000000000000@g.us")
		var invalid pkgError.ValidationError
		require.ErrorAs(t, err, &invalid, name)
	}
	key, err := react("theirs", sendOnlyFriend, sendOnlyFriend)
	require.NoError(t, err)
	require.False(t, key.GetFromMe())
	_, err = revoke("theirs", sendOnlyFriend, sendOnlyFriend)
	require.Error(t, err, "WhatsApp cannot delete the other person's message in a chat of two")
	require.Nil(t, sent)

	_, err = msg.UpdateMessage(ctx, domainMessage.UpdateMessageRequest{MessageID: "never-heard-of", Phone: sendOnlyFriend, Message: "new"})
	require.ErrorIs(t, err, pkgError.ErrSendOnlyNotOwnMessage)
	require.Nil(t, sent)

	// What is remembered is the id, and only of what the number sent.
	n, err := repo.CountDeviceContent("d_1", domainChatStorage.SendOnlyScope{})
	require.NoError(t, err)
	require.Zero(t, n)
	known, err := repo.MessageWasSent("just-sent", "27820000002@s.whatsapp.net")
	require.NoError(t, err)
	require.False(t, known, "another number did not send it")
	require.NoError(t, repo.DeleteDeviceData("27820000001@s.whatsapp.net"))
	known, err = repo.MessageWasSent("just-sent", "27820000001@s.whatsapp.net")
	require.NoError(t, err)
	require.False(t, known)
	require.Equal(t, "SEND_ONLY", pkgError.ErrSendOnlyWhoseMessage.ErrCode())

	// An ordinary number goes on as it did.
	require.NoError(t, m.SetSendOnly("d_1", false, domainChatStorage.SendOnlyScope{}))
	key, err = revoke("never-heard-of", sendOnlyFriend, "")
	require.NoError(t, err)
	require.True(t, key.GetFromMe())
	require.NoError(t, repo.StoreMessage(&domainChatStorage.Message{ID: "in-group", ChatJID: group.String(), DeviceID: "27820000001@s.whatsapp.net",
		Sender: sendOnlyFriend, Content: "x", Timestamp: now}))
	key, err = revoke("in-group", group.String(), "")
	require.NoError(t, err)
	require.Equal(t, sendOnlyFriend, key.GetParticipant())
}

// A download that is running when the number is made send only leaves no file.
func TestADownloadEndingAfterTheSwitchLeavesNoFile(t *testing.T) {
	media := t.TempDir()
	oldRoot, oldExtract := MediaRootHook, extractMedia
	MediaRootHook = func(context.Context) (string, string, bool) { return media, "/files", true }
	t.Cleanup(func() { MediaRootHook, extractMedia = oldRoot, oldExtract })
	channel := types.NewJID("120363000000000001", types.NewsletterServer)
	jpeg := &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg"), DirectPath: proto.String("/x"), URL: proto.String("https://mmg.whatsapp.net/x"),
		MediaKey: []byte("k"), FileSHA256: []byte("s"), FileEncSHA256: []byte("e"), FileLength: proto.Uint64(1)}
	downloads := map[string]func(ctx context.Context, repo domainChatStorage.IChatStorageRepository) error{
		"a chat's": func(ctx context.Context, repo domainChatStorage.IChatStorageRepository) error {
			msg := serviceMessage{chatStorageRepo: repo, validateJIDFn: func(_ *whatsmeow.Client, jid string) (types.JID, error) { return utils.ParseJID(jid) }}
			_, err := msg.DownloadMedia(ctx, domainMessage.DownloadMediaRequest{MessageID: "m1", Phone: sendOnlyFriend})
			return err
		},
		"a channel's": func(ctx context.Context, _ domainChatStorage.IChatStorageRepository) error {
			news := serviceNewsletter{validateJIDFn: func(*whatsmeow.Client, string) (types.JID, error) { return channel, nil },
				getMessagesFn: func(context.Context, *whatsmeow.Client, types.JID, *whatsmeow.GetNewsletterMessagesParams) ([]*types.NewsletterMessage, error) {
					return []*types.NewsletterMessage{{MessageServerID: 7, Timestamp: time.Now(), Message: &waE2E.Message{ImageMessage: jpeg}}}, nil
				}}
			_, err := news.DownloadMedia(ctx, domainNewsletter.DownloadMediaRequest{NewsletterID: channel.String(), ServerID: 7})
			return err
		},
	}
	for name, download := range downloads {
		for _, flip := range []bool{false, true} {
			repo, m, ctx := sendOnlyFixture(t)
			require.NoError(t, repo.StoreMessage(&domainChatStorage.Message{ID: "m1", ChatJID: sendOnlyFriend, DeviceID: "27820000001@s.whatsapp.net",
				Sender: sendOnlyFriend, MediaType: "image", Filename: "a.jpg", URL: jpeg.GetURL(), DirectPath: "/x", MediaKey: []byte("k"),
				FileSHA256: []byte("s"), FileEncSHA256: []byte("e"), FileLength: 1, Timestamp: time.Now()}))
			var file string
			extractMedia = func(_ context.Context, _ *whatsmeow.Client, dir string, _ whatsmeow.DownloadableMessage) (utils.ExtractedMedia, error) {
				if flip {
					require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
				}
				file = filepath.Join(dir, "a.jpg")
				return utils.ExtractedMedia{MediaPath: file, MimeType: "image/jpeg"}, os.WriteFile(file, []byte("x"), 0o600)
			}
			err := download(ctx, repo)
			if !flip {
				require.NoError(t, err, name)
				require.FileExists(t, file, name)
				continue
			}
			require.ErrorIs(t, err, pkgError.ErrSendOnly, name)
			require.NoFileExists(t, file, name)
		}
	}
}

// A scheduled forward has nothing to copy once its number is send only, today
// or on any later run: it ends there and does not try again.
func TestAScheduledForwardEndsWhenItsNumberIsSendOnly(t *testing.T) {
	repo, m, ctx := sendOnlyFixture(t)
	service := NewScheduleService(repo, &serviceSend{chatStorageRepo: repo}, m, t.TempDir())
	service.now = func() time.Time { return scheduleTestNow }
	job := newScheduleTestJob("job", "daily", scheduleTestNow.Add(-time.Minute))
	job.DeviceID, job.MessageType, job.PayloadJSON = "d_1", "forward", `{"phone":"27839990000","message_id":"m1"}`
	claimed := claimScheduleTestJob(t, service, repo, job)
	require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	require.ErrorIs(t, service.deliver(ctx, claimed), pkgError.ErrSendOnly)
	stored, err := repo.GetScheduledSend("d_1", "job")
	require.NoError(t, err)
	require.Equal(t, scheduleStatusFailed, stored.Status)
	require.Equal(t, "{}", stored.PayloadJSON)
	require.NoDirExists(t, filepath.Join(service.mediaRoot, "scheduled", "job"))
}
