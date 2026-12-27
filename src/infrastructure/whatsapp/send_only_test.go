package whatsapp_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// secretText is in every message the tests send, so one search over the logs
// and files finds any that leaked.
const secretText = "PRIVATE-WORDS"

// contentTables is every table that can hold what was said, or to whom.
var contentTables = []string{"messages", "chats", "message_reactions", "message_edits", "poll_definitions",
	"chatwoot_message_links", "chatwoot_forward_queue"}

type bench struct {
	db      *sql.DB
	repo    domainChatStorage.IChatStorageRepository
	storage string
	logs    *syncBuffer
	mu      sync.Mutex
	hooks   map[string]int // webhook calls by device_id
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// eventLog writes whatsmeow-style log lines to the same buffer as logrus.
type eventLog struct{ w io.Writer }

func (l eventLog) Errorf(f string, a ...any) { fmt.Fprintf(l.w, f+"\n", a...) }
func (l eventLog) Warnf(f string, a ...any)  { fmt.Fprintf(l.w, f+"\n", a...) }
func (l eventLog) Infof(f string, a ...any)  { fmt.Fprintf(l.w, f+"\n", a...) }
func (l eventLog) Debugf(f string, a ...any) { fmt.Fprintf(l.w, f+"\n", a...) }
func (l eventLog) Sub(string) waLog.Logger   { return l }

func newBench(t *testing.T) *bench {
	t.Helper()
	b := &bench{hooks: map[string]int{}, logs: &syncBuffer{}, storage: t.TempDir()}
	db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	b.db = db
	b.repo = chatstorage.NewStorageRepository(db)
	require.NoError(t, b.repo.InitializeSchema())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		id, _ := p["device_id"].(string)
		b.mu.Lock()
		b.hooks[id]++
		b.mu.Unlock()
	}))
	t.Cleanup(srv.Close)

	oldHooks, oldStorage, oldDownload := config.WhatsappWebhook, config.PathStorages, config.WhatsappAutoDownloadMedia
	config.WhatsappWebhook, config.PathStorages, config.WhatsappAutoDownloadMedia = []string{srv.URL}, b.storage, true
	oldLevel, oldOut := logrus.GetLevel(), logrus.StandardLogger().Out
	logrus.SetLevel(logrus.DebugLevel)
	logrus.SetOutput(b.logs)
	restoreLog := whatsapp.SwapEventLog(eventLog{b.logs})
	t.Cleanup(func() {
		config.WhatsappWebhook, config.PathStorages, config.WhatsappAutoDownloadMedia = oldHooks, oldStorage, oldDownload
		logrus.SetLevel(oldLevel)
		logrus.SetOutput(oldOut)
		restoreLog()
	})
	return b
}

func (b *bench) hookCalls(jid string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hooks[jid]
}

// device registers slot id, paired as number, with a real whatsmeow store.
func (b *bench) device(t *testing.T, id, number string) *whatsapp.DeviceInstance {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, "file:"+filepath.Join(t.TempDir(), "wa.db")+"?_foreign_keys=on&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	container := sqlstore.NewWithDB(db, "sqlite3", waLog.Noop)
	require.NoError(t, container.Upgrade(context.Background()))
	dev := container.NewDevice()
	jid := types.NewADJID(number, 0, 7)
	dev.ID = &jid
	inst := whatsapp.NewDeviceInstance(id, whatsmeow.NewClient(dev, waLog.Noop), b.repo)
	require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: id, JID: inst.JID(), ADJID: inst.ADJID()}))
	return inst
}

func (b *bench) rows(t *testing.T, table string, keys ...string) int {
	t.Helper()
	total := 0
	for _, k := range keys {
		var n int
		require.NoError(t, b.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE device_id = ?", k).Scan(&n))
		total += n
	}
	return total
}

func (b *bench) contentRows(t *testing.T, inst *whatsapp.DeviceInstance) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range contentTables {
		if n := b.rows(t, table, inst.ID(), inst.JID(), inst.ADJID()); n > 0 {
			out[table] = n
		}
	}
	return out
}

func (b *bench) files(t *testing.T) []string {
	t.Helper()
	var out []string
	require.NoError(t, filepath.WalkDir(b.storage, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, filepath.Base(p))
		}
		return err
	}))
	return out
}

var friend = types.NewJID("27839990000", types.DefaultUserServer)

func incoming(id string, msg *waE2E.Message) *events.Message {
	return &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: friend, Sender: friend}, ID: id, PushName: "Friend", Timestamp: time.Now()},
		Message: msg, RawMessage: msg,
	}
}

func key(id string) *waCommon.MessageKey {
	return &waCommon.MessageKey{RemoteJID: proto.String(friend.String()), FromMe: proto.Bool(false), ID: proto.String(id)}
}

func textMessage() *waE2E.Message { return &waE2E.Message{Conversation: proto.String(secretText)} }

func historySync() *events.HistorySync {
	kind := waHistorySync.HistorySync_RECENT
	now := uint64(time.Now().Unix())
	return &events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: &kind, Conversations: []*waHistorySync.Conversation{{
		ID: proto.String(friend.String()), ConversationTimestamp: &now,
		Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{
			Key: key("h1"), Message: textMessage(), MessageTimestamp: &now,
		}}},
	}}}}
}

// everyKind is one of each thing WhatsApp sends that carries, or points at,
// what somebody said.
func everyKind() map[string]any {
	return map[string]any{
		"text": incoming("m1", textMessage()),
		"image": incoming("m2", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption: proto.String(secretText), Mimetype: proto.String("image/jpeg"), URL: proto.String("https://mmg.whatsapp.net/x"),
			DirectPath: proto.String("/x"), MediaKey: []byte("k"), FileSHA256: []byte("s"), FileEncSHA256: []byte("e"),
		}}),
		"reaction": incoming("m3", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: key("m1"), Text: proto.String("👍")}}),
		"edit": incoming("m4", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: key("m1"), EditedMessage: &waE2E.Message{Conversation: proto.String(secretText + " edited")},
		}}),
		"poll": incoming("m5", &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{
			Name: proto.String(secretText), Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("yes")}, {OptionName: proto.String("no")}},
		}}),
		"history": historySync(),
	}
}

var kinds = []string{"text", "image", "reaction", "edit", "poll", "history"}

func TestSendOnlyNumberKeepsNothingWhileItsNeighbourKeepsAll(t *testing.T) {
	b := newBench(t)
	quiet, normal := b.device(t, "d_quiet", "27820000001"), b.device(t, "d_normal", "27820000002")
	require.NoError(t, b.repo.SetDeviceSendOnly("d_quiet", true, domainChatStorage.SendOnlyScope{}))

	evts := everyKind()
	for _, k := range kinds {
		whatsapp.HandleEvent(context.Background(), quiet, evts[k])
	}
	require.NotContains(t, b.logs.String(), secretText, "message text reached the logs")
	require.Empty(t, b.files(t), "files were written for a send-only number")

	evts = everyKind()
	for _, k := range kinds {
		whatsapp.HandleEvent(context.Background(), normal, evts[k])
	}
	// The neighbour proves the events are real: they store, dump and forward.
	require.Eventually(t, func() bool { return b.hookCalls(normal.JID()) >= 5 }, 10*time.Second, 20*time.Millisecond)
	kept := b.contentRows(t, normal)
	for _, table := range []string{"messages", "chats", "message_reactions", "message_edits", "poll_definitions"} {
		require.NotZero(t, kept[table], "the normal number should have stored %s", table)
	}
	require.Len(t, b.files(t), 1, "the normal number's history dump")

	require.Empty(t, b.contentRows(t, quiet))
	require.Zero(t, b.hookCalls(quiet.JID()))
	require.Zero(t, b.hookCalls(quiet.ID()))
}

// The storage layer refuses on its own: every write method, called straight on
// the repository the way the send and Chatwoot code does.
func TestStorageKeepsNothingForASendOnlyNumberWhoeverWrites(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_quiet", "27820000001")
	require.NoError(t, b.repo.SetDeviceSendOnly("d_quiet", true, domainChatStorage.SendOnlyScope{}))
	ctx := whatsapp.ContextWithDevice(context.Background(), inst)
	jid, chat := inst.JID(), friend.String()
	now := time.Now()

	msg := func(id string) *domainChatStorage.Message {
		return &domainChatStorage.Message{ID: id, ChatJID: chat, DeviceID: jid, Sender: chat, Content: secretText, Timestamp: now}
	}
	writes := map[string]func() error{
		"StoreChat": func() error {
			return b.repo.StoreChat(&domainChatStorage.Chat{DeviceID: jid, JID: chat, Name: "Friend", LastMessageTime: now})
		},
		"StoreChat by slot": func() error {
			return b.repo.StoreChat(&domainChatStorage.Chat{DeviceID: "d_quiet", JID: chat, Name: "Friend", LastMessageTime: now})
		},
		"StoreMessage":       func() error { return b.repo.StoreMessage(msg("a")) },
		"StoreMessagesBatch": func() error { return b.repo.StoreMessagesBatch([]*domainChatStorage.Message{msg("b"), msg("c")}) },
		"StoreMessageEdit": func() error {
			return b.repo.StoreMessageEdit(&domainChatStorage.MessageEdit{OriginalMessageID: "a", EditEventID: "e", ChatJID: chat, DeviceID: jid, EditedAt: now, NewContent: secretText})
		},
		"CreateMessage":      func() error { return b.repo.CreateMessage(ctx, incoming("d", textMessage())) },
		"CreateMessage edit": func() error { return b.repo.CreateMessage(ctx, everyKind()["edit"].(*events.Message)) },
		"CreateReaction":     func() error { return b.repo.CreateReaction(ctx, everyKind()["reaction"].(*events.Message)) },
		"StoreSentMessageWithContext": func() error {
			return b.repo.StoreSentMessageWithContext(ctx, "s", jid, chat, secretText, now, textMessage())
		},
		"UpsertPollDefinition": func() error {
			return b.repo.UpsertPollDefinition(&domainChatStorage.PollDefinition{DeviceID: jid, ChatJID: chat, PollMessageID: "p", Question: secretText})
		},
		"UpsertChatwootMessageLink": func() error {
			return b.repo.UpsertChatwootMessageLink(&domainChatStorage.ChatwootMessageLink{DeviceID: jid, WhatsAppMessageID: "a", WhatsAppChatJID: chat, ChatwootMessageID: 1, ChatwootConversationID: 1})
		},
	}
	for name, write := range writes {
		// A refused write is not a failure: a send that worked must not be
		// reported, or logged, as if it had not.
		require.NoError(t, write(), name)
		require.Empty(t, b.contentRows(t, inst), name)
	}
}

func TestTurningSendOnlyOffStartsStoringAgain(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m1", textMessage()))
	require.Empty(t, b.contentRows(t, inst))
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", false, domainChatStorage.SendOnlyScope{}))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m2", textMessage()))
	require.Equal(t, 1, b.contentRows(t, inst)["messages"])
	require.Eventually(t, func() bool { return b.hookCalls(inst.JID()) == 1 }, 10*time.Second, 10*time.Millisecond)
}

// The first history sync can arrive before the slot's number is saved: only
// the slot id says it is send-only then.
func TestSendOnlyHoldsBeforeTheNumberIsSaved(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_1"}))
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	whatsapp.HandleEvent(context.Background(), inst, historySync())
	whatsapp.HandleEvent(context.Background(), inst, incoming("m1", textMessage()))
	require.Empty(t, b.contentRows(t, inst))
	require.Empty(t, b.files(t))
}

// After an unlink the row is gone or its number cleared; what is still in
// flight for that number must not land either.
func TestSendOnlyHoldsForEventsAfterTheSlotIsGone(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m1", textMessage()))
	require.NoError(t, b.repo.DeleteDeviceRecord("d_1"))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m2", textMessage()))
	require.Empty(t, b.contentRows(t, inst))
}

// If the setting cannot be read, nothing is stored.
func TestUnreadableSettingStoresNothing(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	_, err := b.db.Exec("ALTER TABLE devices RENAME TO devices_away")
	require.NoError(t, err)
	require.True(t, whatsapp.SendOnly(inst))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m1", textMessage()))
	require.NotContains(t, b.logs.String(), secretText)
	require.Empty(t, b.contentRows(t, inst))
}

// A send-only number that signs in again keeps the setting, like its name.
func TestSendOnlySurvivesReconnectAndSignOut(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	for _, jid := range []string{"", inst.JID()} {
		require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_1", JID: jid}))
		rec, err := b.repo.GetDeviceRecord("d_1")
		require.NoError(t, err)
		require.True(t, rec.SendOnly)
	}
}

// The setting is flipped while messages are arriving: whichever wins, none
// are left behind.
func TestFlippingSendOnlyWhileMessagesArriveLeavesNone(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				whatsapp.HandleEvent(context.Background(), inst, incoming(fmt.Sprintf("m%d-%d", w, i), textMessage()))
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	err := b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{})
	wg.Wait()
	require.NoError(t, err)
	require.Empty(t, b.contentRows(t, inst))
}

// Shape: a table keyed by device either has the send-only guard or is listed
// here with why it does not need it.
func TestEveryDeviceTableHasTheSendOnlyGuardOrAReason(t *testing.T) {
	b := newBench(t)
	exempt := map[string]string{
		"devices":                 "the setting itself",
		"chatwoot_device_configs": "configuration, no messages",
		"send_only_sent_ids":      "ids only, so a send-only number can delete its own message",
		"scheduled_sends":         "pending sends must run; their text is cleared once they finish",
	}
	rows, err := b.db.Query(`SELECT m.name FROM sqlite_master m WHERE m.type = 'table'
		AND EXISTS (SELECT 1 FROM pragma_table_info(m.name) WHERE name = 'device_id')`)
	require.NoError(t, err)
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, tables)
	for _, name := range tables {
		if exempt[name] != "" {
			continue
		}
		var n int
		require.NoError(t, b.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ?
			AND sql LIKE '%BEFORE INSERT%' AND sql LIKE '%RAISE(IGNORE)%'`, name).Scan(&n))
		require.Equal(t, 1, n, "table %s stores rows per device but has no send-only guard", name)
		require.Contains(t, strings.Join(contentTables, " "), name, "add %s to contentTables", name)
	}
}

func (b *bench) schedule(t *testing.T, id, deviceID, status string) {
	t.Helper()
	now := time.Now()
	require.NoError(t, b.repo.CreateScheduledSend(&domainChatStorage.ScheduledSend{ID: id, DeviceID: deviceID, MessageType: "text",
		PayloadJSON: `{"message":"` + secretText + `"}`, AssetsJSON: `{"image":{}}`, Summary: secretText, Status: status,
		ScheduledAt: now, NextRunAt: now, Timezone: "UTC", Recurrence: "once"}))
}

func (b *bench) scheduled(t *testing.T, deviceID, id string) *domainChatStorage.ScheduledSend {
	t.Helper()
	job, err := b.repo.GetScheduledSend(deviceID, id)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

// Turning it on for a number that already has messages clears that number,
// files and all, and nobody else; what is waiting to be sent stays.
func TestTurningSendOnlyOnClearsOnlyThatNumber(t *testing.T) {
	b := newBench(t)
	mine, other := b.device(t, "d_mine", "27820000001"), b.device(t, "d_other", "278200000012") // a number mine is a prefix of
	m := whatsapp.NewDeviceManager(nil, nil, b.repo)
	m.AddDevice(mine)
	m.AddDevice(other)
	for _, inst := range []*whatsapp.DeviceInstance{mine, other} {
		evts := everyKind()
		for _, k := range kinds {
			whatsapp.HandleEvent(context.Background(), inst, evts[k])
		}
		require.NoError(t, b.repo.UpsertChatwootMessageLink(&domainChatStorage.ChatwootMessageLink{DeviceID: inst.JID(), WhatsAppMessageID: "m1",
			WhatsAppChatJID: friend.String(), ChatwootMessageID: 1, ChatwootConversationID: 1}))
		b.schedule(t, inst.ID()+"-active", inst.ID(), "active")
		b.schedule(t, inst.ID()+"-paused", inst.ID(), "paused")
		b.schedule(t, inst.ID()+"-done", inst.ID(), "completed")
	}
	// Webhook copies of these events carry on in the background; wait them out.
	require.Eventually(t, func() bool { return b.hookCalls(mine.JID()) >= 5 && b.hookCalls(other.JID()) >= 5 }, 10*time.Second, 20*time.Millisecond)
	before := b.contentRows(t, other)
	n, err := b.repo.CountDeviceContent("d_mine", domainChatStorage.SendOnlyScope{})
	require.NoError(t, err)
	require.NotZero(t, n)
	require.Len(t, b.files(t), 2)

	require.NoError(t, m.SetSendOnly("d_mine", true, domainChatStorage.SendOnlyScope{}))

	require.Empty(t, b.contentRows(t, mine))
	require.Equal(t, before, b.contentRows(t, other))
	files := b.files(t)
	require.Len(t, files, 1)
	require.Contains(t, files[0], "278200000012")
	for _, id := range []string{"d_mine-active", "d_mine-paused"} {
		job := b.scheduled(t, "d_mine", id)
		require.Contains(t, job.PayloadJSON, secretText)
		require.Equal(t, `{"image":{}}`, job.AssetsJSON)
	}
	require.NotContains(t, b.scheduled(t, "d_mine", "d_mine-done").PayloadJSON+b.scheduled(t, "d_mine", "d_mine-done").Summary, secretText)
	require.Contains(t, b.scheduled(t, "d_other", "d_other-done").PayloadJSON, secretText)

	// One that finishes later loses its text then.
	_, err = b.repo.SetScheduledSendStatus("d_mine", "d_mine-active", []string{"active"}, "cancelled", nil)
	require.NoError(t, err)
	job := b.scheduled(t, "d_mine", "d_mine-active")
	require.Equal(t, "cancelled", job.Status)
	require.NotContains(t, job.PayloadJSON+job.Summary, secretText)
}

// A slot whose number signed out still has that number's messages, stored
// under the number: they go too, unless another slot has the number now.
func TestTurningSendOnlyOnClearsTheNumberTheSlotHadBefore(t *testing.T) {
	b := newBench(t)
	m := whatsapp.NewDeviceManager(nil, nil, b.repo)
	old := b.device(t, "d_old", "27820000001")
	m.AddDevice(whatsapp.NewDeviceInstance("d_old", nil, b.repo))
	whatsapp.HandleEvent(context.Background(), old, incoming("m1", textMessage()))
	require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_old"})) // signed out

	taken := b.device(t, "d_new", "27820000001")
	whatsapp.HandleEvent(context.Background(), taken, historySync())
	former := domainChatStorage.SendOnlyScope{FormerKeys: []string{old.JID()}}
	require.NoError(t, m.SetSendOnly("d_old", true, former))
	require.NotEmpty(t, b.contentRows(t, taken), "the number belongs to another slot now")
	require.Len(t, b.files(t), 1, "and so does its history file")

	require.NoError(t, b.repo.DeleteDeviceRecord("d_new"))
	require.NoError(t, m.SetSendOnly("d_old", true, former))
	require.Empty(t, b.contentRows(t, old))
	require.Empty(t, b.files(t))
}

func TestSendOnlyForAnUnknownSlotIsAnError(t *testing.T) {
	b := newBench(t)
	require.ErrorIs(t, b.repo.SetDeviceSendOnly("nope", true, domainChatStorage.SendOnlyScope{}), sql.ErrNoRows)
	require.Error(t, whatsapp.NewDeviceManager(nil, nil, b.repo).SetSendOnly("nope", true, domainChatStorage.SendOnlyScope{}))
}

// everyMedia is one message per kind of file WhatsApp carries.
func everyMedia() map[string]*waE2E.Message {
	image := &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}
	return map[string]*waE2E.Message{
		"image": {ImageMessage: image}, "audio": {AudioMessage: &waE2E.AudioMessage{}}, "document": {DocumentMessage: &waE2E.DocumentMessage{}},
		"sticker": {StickerMessage: &waE2E.StickerMessage{}}, "video": {VideoMessage: &waE2E.VideoMessage{}}, "ptv": {PtvMessage: &waE2E.VideoMessage{}},
		"header image":    {InteractiveMessage: &waE2E.InteractiveMessage{Header: &waE2E.InteractiveMessage_Header{Media: &waE2E.InteractiveMessage_Header_ImageMessage{ImageMessage: image}}}},
		"header video":    {InteractiveMessage: &waE2E.InteractiveMessage{Header: &waE2E.InteractiveMessage_Header{Media: &waE2E.InteractiveMessage_Header_VideoMessage{VideoMessage: &waE2E.VideoMessage{}}}}},
		"header document": {InteractiveMessage: &waE2E.InteractiveMessage{Header: &waE2E.InteractiveMessage_Header{Media: &waE2E.InteractiveMessage_Header_DocumentMessage{DocumentMessage: &waE2E.DocumentMessage{}}}}},
	}
}

// A file still downloading when its number is made send only is removed when
// it lands, whichever step was downloading it.
func TestMediaLandingAfterTheSwitchIsRemoved(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	oldMedia := config.PathMedia
	config.PathMedia = filepath.Join(b.storage, "media")
	t.Cleanup(func() { config.PathMedia = oldMedia })
	flip := false
	var landed atomic.Int32
	whatsapp.SwapMediaDownload(t, func(dir string) (string, error) {
		path := filepath.Join(dir, fmt.Sprintf("f%d.bin", landed.Load()))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		if flip {
			if err := b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}); err != nil {
				return "", err
			}
		}
		err := os.WriteFile(path, []byte("x"), 0o600)
		landed.Add(1)
		return path, err
	})
	for name, msg := range everyMedia() {
		for _, flip = range []bool{false, true} {
			require.NoError(t, b.repo.SetDeviceSendOnly("d_1", false, domainChatStorage.SendOnlyScope{}))
			calls, before := b.hookCalls(inst.JID()), landed.Load()
			whatsapp.ForwardMessage(whatsapp.ContextWithDevice(context.Background(), inst), inst, incoming("m1", msg))
			require.Greater(t, landed.Load(), before, "%s was not downloaded", name)
			if flip {
				require.Empty(t, b.files(t), name)
				require.Equal(t, calls, b.hookCalls(inst.JID()), name)
			} else {
				require.Len(t, b.files(t), 1, name)
				require.Equal(t, calls+1, b.hookCalls(inst.JID()), name)
			}
			require.NoError(t, os.RemoveAll(config.PathMedia))
		}
	}
}

// The live database is at migration 49, with numbers and messages in it.
func TestAFilledDatabaseFromBeforeSendOnlyUpgradesIntact(t *testing.T) {
	db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	b := &bench{db: db, repo: chatstorage.NewStorageRepository(db)}
	require.NoError(t, b.repo.InitializeSchema())
	// Put it back to 49: that release had neither the column nor the triggers.
	names, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'send_only_%'`)
	require.NoError(t, err)
	var triggers []string
	for names.Next() {
		var n string
		require.NoError(t, names.Scan(&n))
		triggers = append(triggers, n)
	}
	require.NoError(t, names.Close())
	require.Len(t, triggers, 8)
	for _, n := range triggers {
		_, err = db.Exec("DROP TRIGGER " + n)
		require.NoError(t, err)
	}
	for _, q := range []string{"ALTER TABLE devices DROP COLUMN send_only", "DELETE FROM schema_info WHERE version > 49"} {
		_, err = db.Exec(q)
		require.NoError(t, err)
	}
	insts := []*whatsapp.DeviceInstance{}
	for i := 1; i <= 3; i++ {
		id, jid := fmt.Sprintf("d_%d", i), types.NewADJID(fmt.Sprintf("2782000000%d", i), 0, 7)
		inst := whatsapp.NewDeviceInstance(id, &whatsmeow.Client{Store: &store.Device{ID: &jid}}, b.repo)
		insts = append(insts, inst)
		require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: id, JID: inst.JID(), ADJID: inst.ADJID()}))
		ctx := whatsapp.ContextWithDevice(context.Background(), inst)
		require.NoError(t, b.repo.CreateMessage(ctx, incoming("m1", textMessage())))
		require.NoError(t, b.repo.CreateReaction(ctx, everyKind()["reaction"].(*events.Message)))
		b.schedule(t, id+"-done", id, "completed")
	}
	dump := func() string {
		var out strings.Builder
		for _, table := range append([]string{"devices", "scheduled_sends"}, contentTables...) {
			rows, err := db.Query("SELECT * FROM " + table + " ORDER BY 1, 2, 3")
			require.NoError(t, err)
			cols, err := rows.Columns()
			require.NoError(t, err)
			for rows.Next() {
				vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				require.NoError(t, rows.Scan(ptrs...))
				for i, c := range cols {
					if c != "send_only" {
						fmt.Fprintf(&out, "%s.%s=%v\n", table, c, vals[i])
					}
				}
			}
			require.NoError(t, rows.Close())
		}
		return out.String()
	}
	before := dump()
	require.Contains(t, before, secretText)

	require.NoError(t, b.repo.InitializeSchema())
	require.NoError(t, b.repo.InitializeSchema(), "and a restart after it")

	require.Equal(t, before, dump())
	for _, inst := range insts {
		rec, err := b.repo.GetDeviceRecord(inst.ID())
		require.NoError(t, err)
		require.False(t, rec.SendOnly)
		require.False(t, whatsapp.SendOnly(inst))
		require.NoError(t, b.repo.CreateMessage(whatsapp.ContextWithDevice(context.Background(), inst), incoming("m2", textMessage())))
		require.Equal(t, 2, b.contentRows(t, inst)["messages"], "still stores")
	}
}

// Made send only after the history event was let in and before its file exists:
// the switch had nothing to delete yet, so the file goes when it is written.
func TestAHistoryFileWrittenAfterTheSwitchIsRemoved(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	m := whatsapp.NewDeviceManager(nil, nil, b.repo)
	m.AddDevice(inst)
	flipped := false
	whatsapp.HistoryCutoffHook = func() (time.Time, bool) { // called right before the file is opened
		if !flipped {
			flipped = true
			require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
		}
		return time.Time{}, false
	}
	t.Cleanup(func() { whatsapp.HistoryCutoffHook = nil })
	whatsapp.HandleEvent(context.Background(), inst, historySync())
	require.True(t, flipped)
	require.Empty(t, b.files(t))
	require.Empty(t, b.contentRows(t, inst))
}

// One number, one setting: changing it in one slot changes every slot linked
// to that number, and it stays when the slot it was changed in goes.
func TestTheSettingReachesEverySlotOfTheNumber(t *testing.T) {
	b := newBench(t)
	b.device(t, "d_1", "27820000001")
	second := b.device(t, "d_2", "27820000001")
	b.device(t, "d_3", "27820000002")
	flags := func() (out [3]bool) {
		for i, id := range []string{"d_1", "d_2", "d_3"} {
			rec, err := b.repo.GetDeviceRecord(id)
			require.NoError(t, err)
			out[i] = rec.SendOnly
		}
		return out
	}
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	require.Equal(t, [3]bool{true, true, false}, flags())
	require.NoError(t, b.repo.DeleteDeviceRecord("d_1"))
	require.True(t, whatsapp.SendOnly(second))
	b.device(t, "d_1", "27820000001")
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", false, domainChatStorage.SendOnlyScope{}))
	require.Equal(t, [3]bool{false, false, false}, flags())
}

// While the setting cannot be read, a number goes on as it last was. That
// answer is that number's: a slot linked to another one since starts closed.
func TestAnUnreadableSettingKeepsTheLastAnswer(t *testing.T) {
	b := newBench(t)
	m := whatsapp.NewDeviceManager(nil, nil, b.repo)
	plain, private := b.device(t, "d_1", "27820000001"), b.device(t, "d_2", "27820000002")
	twin, never := b.device(t, "d_3", "27820000002"), b.device(t, "d_4", "27820000004")
	for _, inst := range []*whatsapp.DeviceInstance{plain, private, twin, never} {
		m.AddDevice(inst)
	}
	require.False(t, whatsapp.SendOnly(plain))
	require.False(t, whatsapp.SendOnly(twin))
	require.NoError(t, m.SetSendOnly("d_2", true, domainChatStorage.SendOnlyScope{}))
	_, err := b.db.Exec("ALTER TABLE devices RENAME TO devices_away")
	require.NoError(t, err)
	require.False(t, whatsapp.SendOnly(plain))
	require.True(t, whatsapp.SendOnly(private))
	require.True(t, whatsapp.SendOnly(twin), "its last own reading is older than the change")
	require.True(t, whatsapp.SendOnly(never), "never read: closed")

	calls := b.hookCalls(plain.JID())
	whatsapp.HandleEvent(context.Background(), plain, incoming("m1", textMessage()))
	require.Eventually(t, func() bool { return b.hookCalls(plain.JID()) > calls }, 10*time.Second, 10*time.Millisecond)

	other := types.NewADJID("27820000009", 0, 7)
	plain.GetClient().Store.ID = &other
	plain.UpdateStateFromClient()
	require.True(t, whatsapp.SendOnly(plain), "another number: the old answer is not its")
}

// Copying a number's history to Chatwoot starts when it connects, but there is
// none to copy for a send-only number.
func TestConnectingASendOnlyNumberStartsNoChatwootSync(t *testing.T) {
	b := newBench(t)
	started := whatsapp.CountAutoSyncs(t)
	inst := b.device(t, "d_1", "27820000001")
	whatsapp.HandleEvent(context.Background(), inst, &events.Connected{})
	require.Equal(t, 1, *started)
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	whatsapp.HandleEvent(context.Background(), inst, &events.Connected{})
	require.Equal(t, 1, *started)
}

// Without accounts there is nobody to refuse the link, so the scan settles it.
func TestPairingWithoutAccountsSettlesSendOnly(t *testing.T) {
	b := newBench(t)
	m := whatsapp.SwapDeviceManager(t, b.repo)
	const number = "27820000001"
	old := b.device(t, "d_old", number)
	m.AddDevice(old)
	whatsapp.HandleEvent(context.Background(), old, incoming("m1", textMessage()))
	require.NotEmpty(t, b.contentRows(t, old))
	jid := old.JID()
	require.NoError(t, b.repo.DeleteDeviceRecord("d_old"))
	m.RemoveDevice("d_old")

	require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_1"}))
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true, domainChatStorage.SendOnlyScope{}))
	first := b.device(t, "d_1", number)
	m.AddDevice(first)
	whatsapp.HandleEvent(context.Background(), first, &events.PairSuccess{ID: *first.GetClient().Store.ID})
	require.Zero(t, b.rows(t, "messages", jid))

	second := b.device(t, "d_2", number)
	m.AddDevice(second)
	whatsapp.HandleEvent(context.Background(), second, &events.PairSuccess{ID: *second.GetClient().Store.ID})
	require.NoError(t, b.repo.DeleteDeviceRecord("d_1"))
	require.True(t, whatsapp.SendOnly(second))
	require.False(t, whatsapp.SendOnly(b.device(t, "d_3", "27820000003")))
}

// The ids kept for deleting one's own message go after a few days.
func TestSentIDsAreForgottenInTime(t *testing.T) {
	b := newBench(t)
	require.NoError(t, b.repo.RecordSentID("n", "old"))
	_, err := b.db.Exec(`UPDATE send_only_sent_ids SET sent_at = ?`, time.Now().Add(-73*time.Hour).Unix())
	require.NoError(t, err)
	require.NoError(t, b.repo.RecordSentID("n", "new"))
	count := func() (n int) {
		require.NoError(t, b.db.QueryRow(`SELECT COUNT(*) FROM send_only_sent_ids`).Scan(&n))
		return n
	}
	require.Equal(t, 1, count())
	_, err = b.db.Exec(`UPDATE send_only_sent_ids SET sent_at = ?`, time.Now().Add(-73*time.Hour).Unix())
	require.NoError(t, err)
	_, err = b.repo.PurgeMessagesBefore(time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Zero(t, count())
}
