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
	require.NoError(t, b.repo.SetDeviceSendOnly("d_quiet", true))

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
	require.NoError(t, b.repo.SetDeviceSendOnly("d_quiet", true))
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
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m1", textMessage()))
	require.Empty(t, b.contentRows(t, inst))
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", false))
	whatsapp.HandleEvent(context.Background(), inst, incoming("m2", textMessage()))
	require.Equal(t, 1, b.contentRows(t, inst)["messages"])
}

// The first history sync can arrive before the slot's number is saved: only
// the slot id says it is send-only then.
func TestSendOnlyHoldsBeforeTheNumberIsSaved(t *testing.T) {
	b := newBench(t)
	inst := b.device(t, "d_1", "27820000001")
	require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_1"}))
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true))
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
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true))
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
	require.NoError(t, b.repo.SetDeviceSendOnly("d_1", true))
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
	err := b.repo.SetDeviceSendOnly("d_1", true)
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
	n, err := b.repo.CountDeviceContent("d_mine")
	require.NoError(t, err)
	require.NotZero(t, n)
	require.Len(t, b.files(t), 2)

	require.NoError(t, m.SetSendOnly("d_mine", true))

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
	require.NoError(t, m.SetSendOnly("d_old", true, old.JID()))
	require.NotEmpty(t, b.contentRows(t, taken), "the number belongs to another slot now")

	require.NoError(t, b.repo.DeleteDeviceRecord("d_new"))
	require.NoError(t, m.SetSendOnly("d_old", true, old.JID()))
	require.Empty(t, b.contentRows(t, old))
}

func TestSendOnlyForAnUnknownSlotIsAnError(t *testing.T) {
	b := newBench(t)
	require.ErrorIs(t, b.repo.SetDeviceSendOnly("nope", true), sql.ErrNoRows)
	require.Error(t, whatsapp.NewDeviceManager(nil, nil, b.repo).SetSendOnly("nope", true))
}
