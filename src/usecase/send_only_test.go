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
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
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
