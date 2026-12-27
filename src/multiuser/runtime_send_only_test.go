package multiuser

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/auth"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/owners"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/websocket"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/usecase"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const linkPhone = "27825550177"

// linkBench is a whole multi-user runtime: real accounts, chat storage,
// WhatsApp store and device manager. Numbers are linked by firing the event
// WhatsApp's library fires when a phone has scanned the code.
type linkBench struct {
	rt       *Runtime
	repo     domainChatStorage.IChatStorageRepository
	db       *sql.DB
	wa       *sqlstore.Container
	dm       *whatsapp.DeviceManager
	settings Settings
	ann, ben *store.User
	device   uint16
}

func newLinkBench(t *testing.T) *linkBench {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	b := &linkBench{db: db, repo: chatstorage.NewStorageRepository(db), wa: newRuntimeTestSQLStore(t)}
	require.NoError(t, b.repo.InitializeSchema())
	oldMedia, oldStorage := config.PathMedia, config.PathStorages
	config.PathMedia, config.PathStorages = t.TempDir(), t.TempDir()
	t.Cleanup(func() { config.PathMedia, config.PathStorages = oldMedia, oldStorage })
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() { // stands in for the browser hub, which nothing here runs
		for {
			select {
			case <-websocket.Broadcast:
			case <-done:
				return
			}
		}
	}()
	b.settings = Settings{Enabled: true, DBURI: "file:" + filepath.Join(t.TempDir(), "a.db"), ProductName: "WTF", DefaultMaxDevices: 9,
		PublicURL: "https://wtf.test", SessionSecret: []byte("0123456789abcdef0123456789abcdef"), Superadmins: map[string]bool{}}
	b.start(t)
	b.ann, err = b.rt.Store.CreateUserWithLimit(context.Background(), "+27825550101", 9)
	require.NoError(t, err)
	b.ben, err = b.rt.Store.CreateUserWithLimit(context.Background(), "+27825550102", 9)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.rt.Close() })
	return b
}

// start builds the manager and the runtime over the same databases, as a boot does.
func (b *linkBench) start(t *testing.T) {
	t.Helper()
	b.dm = whatsapp.NewDeviceManager(b.wa, nil, b.repo)
	require.NoError(t, b.dm.LoadExistingDevices(context.Background()))
	rt, err := Setup(b.settings, b.dm, usecase.NewDeviceService(b.dm, nil), t.TempDir())
	require.NoError(t, err)
	b.rt = rt
}

func (b *linkBench) restart(t *testing.T) {
	t.Helper()
	require.NoError(t, b.rt.Close())
	b.start(t)
	b.rt.Start(b.repo)
}

func as(u *store.User) context.Context { return auth.WithUser(context.Background(), u) }

func (b *linkBench) slot(t *testing.T, u *store.User, sendOnly bool) string {
	t.Helper()
	var dev *domainDevice.Device
	var err error
	if sendOnly {
		dev, err = domainDevice.AddSendOnly(as(u), b.rt.Devices, "", nil)
	} else {
		dev, err = b.rt.Devices.AddDevice(as(u), "", nil)
	}
	require.NoError(t, err)
	return dev.ID
}

// scan pairs slot id with phone without telling anybody yet.
func (b *linkBench) scan(t *testing.T, id, phone string) *whatsapp.DeviceInstance {
	t.Helper()
	b.device++
	dev := newRuntimeTestStoreDevice(t, b.wa, types.NewADJID(phone, types.WhatsAppDomain, uint8(b.device)), "Ann")
	inst, ok := b.dm.GetDevice(id)
	require.True(t, ok)
	inst.SetClient(whatsmeow.NewClient(dev, nil))
	inst.UpdateStateFromClient()
	require.NoError(t, b.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: id, JID: inst.JID(), ADJID: inst.ADJID()}))
	return inst
}

// link pairs slot id with phone and waits until the link is accepted, or
// refused and logged out again.
func (b *linkBench) link(t *testing.T, id, phone string) (accepted bool) {
	t.Helper()
	inst := b.scan(t, id, phone)
	whatsapp.EventHook(context.Background(), inst, &events.PairSuccess{})
	require.Eventually(t, func() bool {
		sl, err := b.rt.Store.SlotOf(context.Background(), id)
		require.NoError(t, err)
		accepted = sl.LastPhone == phone && sl.Refusal == "" && inst.JID() != ""
		return accepted || (sl.Refusal != "" && inst.JID() == "")
	}, 6*time.Second, 10*time.Millisecond)
	return accepted
}

func (b *linkBench) sendOnly(t *testing.T, id string) bool {
	t.Helper()
	inst, ok := b.dm.GetDevice(id)
	require.True(t, ok)
	return whatsapp.SendOnly(inst)
}

// message writes one received message for phone, as the event handler would.
func (b *linkBench) message(t *testing.T, id, phone string) {
	t.Helper()
	require.NoError(t, b.repo.StoreMessage(&domainChatStorage.Message{ID: id, ChatJID: "27839990000@s.whatsapp.net",
		DeviceID: phone + "@s.whatsapp.net", Sender: "27839990000@s.whatsapp.net", Content: "private", Timestamp: time.Now()}))
}

func (b *linkBench) kept(t *testing.T, phone string) (n int) {
	t.Helper()
	require.NoError(t, b.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE device_id = ?`, phone+"@s.whatsapp.net").Scan(&n))
	return n
}

// The same person links a send-only number again. The new link is send only in
// its own right, whatever then becomes of the first one.
func TestASecondLinkOfASendOnlyNumberStaysSendOnly(t *testing.T) {
	leave := map[string]func(t *testing.T, b *linkBench, id string){
		"removed": func(t *testing.T, b *linkBench, id string) {
			require.NoError(t, errOf(b.rt.Devices.RemoveDevice(as(b.ann), id)))
		},
		"logged out": func(t *testing.T, b *linkBench, id string) {
			require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ann), id)))
		},
	}
	for name, gone := range leave {
		for _, order := range []string{"send only first", "send only second"} {
			t.Run(name+", "+order, func(t *testing.T) {
				b := newLinkBench(t)
				first := b.slot(t, b.ann, order == "send only first")
				require.True(t, b.link(t, first, linkPhone))
				second := b.slot(t, b.ann, order == "send only second")
				require.True(t, b.link(t, second, linkPhone))
				require.True(t, b.sendOnly(t, first))
				require.True(t, b.sendOnly(t, second))

				// The one that goes is the one the person marked; the other stays.
				marked, other := first, second
				if order == "send only second" {
					marked, other = second, first
				}
				gone(t, b, marked)
				require.True(t, b.sendOnly(t, other))
				b.message(t, "m1", linkPhone)
				require.Zero(t, b.kept(t, linkPhone))

				b.restart(t)
				require.True(t, b.sendOnly(t, other))
				b.message(t, "m2", linkPhone)
				require.Zero(t, b.kept(t, linkPhone))
			})
		}
	}
}

// Signing a send-only number out and linking it again in a new slot is still
// the number the person made send only.
func TestASendOnlyNumberLinkedAgainAfterSigningOutStaysSendOnly(t *testing.T) {
	b := newLinkBench(t)
	first := b.slot(t, b.ann, true)
	require.True(t, b.link(t, first, linkPhone))
	require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ann), first)))
	second := b.slot(t, b.ann, false)
	require.True(t, b.link(t, second, linkPhone))
	require.True(t, b.sendOnly(t, second))

	// Turned off, it stays off: the old slot does not bring it back.
	require.NoError(t, b.rt.Devices.SetSendOnly(as(b.ann), second, domainDevice.SendOnlyChange{}))
	b.message(t, "m1", linkPhone)
	b.restart(t)
	require.False(t, b.sendOnly(t, second))
	require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ann), second)))
	third := b.slot(t, b.ann, false)
	require.True(t, b.link(t, third, linkPhone))
	require.False(t, b.sendOnly(t, third))
	require.Equal(t, 1, b.kept(t, linkPhone))
}

// A link that is refused changes nothing for the account that has the number.
func TestARefusedLinkCannotMakeSomebodyElsesNumberSendOnly(t *testing.T) {
	b := newLinkBench(t)
	anns := b.slot(t, b.ann, false)
	require.True(t, b.link(t, anns, linkPhone))
	b.message(t, "m1", linkPhone)
	bens := b.slot(t, b.ben, true)
	require.False(t, b.link(t, bens, linkPhone))
	require.False(t, b.sendOnly(t, anns))
	require.Equal(t, 1, b.kept(t, linkPhone))
	b.message(t, "m2", linkPhone)
	require.Equal(t, 2, b.kept(t, linkPhone))

	// Nor does Ben's own send-only slot reach a later link of Ann's.
	again := b.slot(t, b.ann, false)
	require.True(t, b.link(t, again, linkPhone))
	require.False(t, b.sendOnly(t, again))
	require.Equal(t, 2, b.kept(t, linkPhone))
}

// What an account kept for a number goes when that number is linked in a
// send-only slot: turning send only off later must not bring it back.
func TestLinkingInASendOnlySlotClearsWhatTheAccountKeptForThatNumber(t *testing.T) {
	b := newLinkBench(t)
	first := b.slot(t, b.ann, false)
	require.True(t, b.link(t, first, linkPhone))
	b.message(t, "m1", linkPhone)
	photo := filepath.Join(config.PathMedia, first, "chat", "a.jpg")
	require.NoError(t, os.MkdirAll(filepath.Dir(photo), 0o755))
	require.NoError(t, os.WriteFile(photo, []byte("x"), 0o600))
	dump := filepath.Join(config.PathStorages, "history-1-"+linkPhone+"@s.whatsapp.net-1-RECENT.json")
	require.NoError(t, os.WriteFile(dump, []byte("x"), 0o600))
	other := b.slot(t, b.ann, false)
	require.True(t, b.link(t, other, "27825550188"))
	b.message(t, "m1", "27825550188")
	require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ann), first)))
	require.Equal(t, 1, b.kept(t, linkPhone))

	second := b.slot(t, b.ann, true)
	require.Equal(t, 1, b.kept(t, linkPhone), "whose number it will be is not known yet")
	require.True(t, b.link(t, second, linkPhone))
	require.Zero(t, b.kept(t, linkPhone))
	require.NoFileExists(t, photo)
	require.NoFileExists(t, dump)
	require.Equal(t, 1, b.kept(t, "27825550188"), "another number of the same account")
	require.NoError(t, b.rt.Devices.SetSendOnly(as(b.ann), second, domainDevice.SendOnlyChange{}))
	require.Zero(t, b.kept(t, linkPhone))
}

// The same number, but another account has had it too: those rows may be theirs.
func TestLinkingInASendOnlySlotLeavesAnotherAccountsMessages(t *testing.T) {
	b := newLinkBench(t)
	bens := b.slot(t, b.ben, false)
	require.True(t, b.link(t, bens, linkPhone))
	b.message(t, "m1", linkPhone)
	require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ben), bens)))
	dump := filepath.Join(config.PathStorages, "history-1-"+linkPhone+"@s.whatsapp.net-1-RECENT.json")
	require.NoError(t, os.WriteFile(dump, []byte("{}"), 0o600))

	anns := b.slot(t, b.ann, true)
	require.True(t, b.link(t, anns, linkPhone))
	require.True(t, b.sendOnly(t, anns))
	require.Equal(t, 1, b.kept(t, linkPhone))
	require.FileExists(t, dump)
	rec, err := b.repo.GetDeviceRecord(bens)
	require.NoError(t, err)
	require.False(t, rec.SendOnly)
}

// The sign-in number has to receive, so it cannot be linked a second time as
// send only: the two links would share one setting.
func TestTheSigninNumberCannotBeLinkedAgainAsSendOnly(t *testing.T) {
	b := newLinkBench(t)
	signin := b.slot(t, b.ann, false)
	require.True(t, b.link(t, signin, linkPhone))
	require.NoError(t, b.rt.Store.SetSetting(context.Background(), store.SettingServiceDeviceID, signin, b.ann.ID))
	b.message(t, "m1", linkPhone)
	second := b.slot(t, b.ann, true)
	require.False(t, b.link(t, second, linkPhone))
	require.False(t, b.sendOnly(t, signin))
	require.Equal(t, 1, b.kept(t, linkPhone))
}

// A restart between the scan and its acceptance: the next start settles it.
func TestAStartSettlesALinkThatWasNeverAccepted(t *testing.T) {
	b := newLinkBench(t)
	first := b.slot(t, b.ann, true)
	require.True(t, b.link(t, first, linkPhone))
	second := b.slot(t, b.ann, false)
	b.scan(t, second, linkPhone) // no event: the server stopped here
	_, before, err := b.rt.Store.ListAudit(context.Background(), store.AuditQuery{Limit: 1})
	require.NoError(t, err)
	b.restart(t)
	_, after, err := b.rt.Store.ListAudit(context.Background(), store.AuditQuery{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, before, after, "a start is nobody's action")
	require.NoError(t, errOf(b.rt.Devices.RemoveDevice(as(b.ann), first)))
	require.True(t, b.sendOnly(t, second))
}

// errOf keeps the error of a call that also says whether WhatsApp logged out.
func errOf(_ bool, err error) error { return err }

// state is what a client that waits for a link sees.
func (b *linkBench) state(t *testing.T, u *store.User, id string) *domainDevice.Device {
	t.Helper()
	d, err := b.rt.Devices.GetDevice(as(u), id)
	require.NoError(t, err)
	list, err := b.rt.Devices.ListDevices(as(u))
	require.NoError(t, err)
	for _, l := range list {
		if l.ID == id {
			require.Equal(t, []any{d.Link, d.LinkRefusal, d.JID}, []any{l.Link, l.LinkRefusal, l.JID}, "the list and the detail disagree")
		}
	}
	return d
}

// Ann's number is linked, Ben scans the same phone in a send-only slot, and the
// server stops before that link was checked. The next start refuses Ben's link
// before his setting can touch Ann's number.
func TestAStartRefusesADuplicateThatWasNeverChecked(t *testing.T) {
	for name, forget := range map[string]bool{"accepted before": false, "linked by an older release": true} {
		t.Run(name, func(t *testing.T) {
			b := newLinkBench(t)
			anns := b.slot(t, b.ann, false)
			require.True(t, b.link(t, anns, linkPhone))
			b.message(t, "m1", linkPhone)
			if forget {
				require.NoError(t, b.rt.Store.AcceptLink(context.Background(), anns, ""))
			}
			bens := b.slot(t, b.ben, true)
			b.scan(t, bens, linkPhone) // the server stopped here
			b.restart(t)

			require.False(t, b.sendOnly(t, anns))
			b.message(t, "m2", linkPhone)
			require.Equal(t, 2, b.kept(t, linkPhone), "Ann's messages are kept, old and new")
			require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ann, anns).Link)
			got := b.state(t, b.ben, bens)
			require.Equal(t, []any{domainDevice.LinkRefused, store.RefusalDuplicate, ""}, []any{got.Link, got.LinkRefusal, got.JID})
			require.True(t, b.sendOnly(t, bens), "his empty slot keeps his choice")

			// Ann is in charge of her number.
			require.NoError(t, b.rt.Devices.SetSendOnly(as(b.ann), anns, domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
			require.Zero(t, b.kept(t, linkPhone))
			require.NoError(t, b.rt.Devices.SetSendOnly(as(b.ann), anns, domainDevice.SendOnlyChange{}))
			require.False(t, b.sendOnly(t, anns))
		})
	}
}

// An accepted link stays even if the other one looks older.
func TestAStartKeepsTheAcceptedLink(t *testing.T) {
	b := newLinkBench(t)
	bens, anns := b.slot(t, b.ben, true), b.slot(t, b.ann, false)
	b.device = 40
	require.True(t, b.link(t, anns, linkPhone))
	require.Eventually(t, func() bool { return b.accepted(t, anns) }, 3*time.Second, 10*time.Millisecond)
	b.device = 3
	b.scan(t, bens, linkPhone)
	b.restart(t)
	require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ann, anns).Link)
	require.Equal(t, domainDevice.LinkRefused, b.state(t, b.ben, bens).Link)
}

// The older link stays, whichever slot comes first and whoever has two.
func TestAStartKeepsEveryLinkOfTheOwner(t *testing.T) {
	b := newLinkBench(t)
	bens := b.slot(t, b.ben, true)
	first, second, other := b.slot(t, b.ann, false), b.slot(t, b.ann, false), b.slot(t, b.ben, false)
	require.True(t, b.link(t, first, linkPhone))
	require.True(t, b.link(t, second, linkPhone))
	require.True(t, b.link(t, other, "27825550188"))
	b.scan(t, bens, linkPhone)
	b.restart(t)
	require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ann, first).Link)
	require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ann, second).Link)
	require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ben, other).Link)
	require.Equal(t, domainDevice.LinkRefused, b.state(t, b.ben, bens).Link)
}

// A client that waits for "linked" is never told so about a link that is then
// refused, however long the refusal takes.
func TestALinkIsLinkedOnlyOnceItWasAccepted(t *testing.T) {
	b := newLinkBench(t)
	anns, bens := b.slot(t, b.ann, false), b.slot(t, b.ben, false)
	require.Equal(t, domainDevice.LinkUnlinked, b.state(t, b.ann, anns).Link)
	b.scan(t, anns, linkPhone)
	got := b.state(t, b.ann, anns)
	require.Equal(t, domainDevice.LinkChecking, got.Link, "scanned, and nobody has checked it yet")
	require.Equal(t, linkPhone+"@s.whatsapp.net", got.JID)
	require.True(t, b.link(t, anns, linkPhone))
	require.Eventually(t, func() bool {
		d, err := b.rt.Devices.GetDevice(as(b.ann), anns)
		return err == nil && d.Link == domainDevice.LinkLinked
	}, 3*time.Second, 10*time.Millisecond)

	inst := b.scan(t, bens, linkPhone)
	whatsapp.EventHook(context.Background(), inst, &events.Connected{}) // may come before the verdict
	whatsapp.EventHook(context.Background(), inst, &events.PairSuccess{})
	whatsapp.EventHook(context.Background(), inst, &events.Connected{})
	require.Eventually(t, func() bool {
		d, err := b.rt.Devices.GetDevice(as(b.ben), bens)
		require.NoError(t, err)
		require.Contains(t, []domainDevice.LinkState{domainDevice.LinkChecking, domainDevice.LinkRefused}, d.Link)
		return d.Link == domainDevice.LinkRefused && d.JID == ""
	}, 6*time.Second, time.Millisecond)
	got = b.state(t, b.ben, bens)
	require.Equal(t, store.RefusalDuplicate, got.LinkRefusal)
	require.WithinDuration(t, time.Now(), *got.LinkRefusedAt, 5*time.Second)

	// Another try starts clean, and works for a number that is his.
	b.scan(t, bens, "27825550188")
	whatsapp.EventHook(context.Background(), inst, &events.PairSuccess{})
	require.Eventually(t, func() bool {
		d, err := b.rt.Devices.GetDevice(as(b.ben), bens)
		require.NoError(t, err)
		require.NotEqual(t, domainDevice.LinkRefused, d.Link, "that was the scan before")
		return d.Link == domainDevice.LinkLinked
	}, 6*time.Second, time.Millisecond)
	require.Empty(t, b.state(t, b.ben, bens).LinkRefusal)
}

// A refused scan does not make Ben one of the number's holders: Ann's messages
// are hers alone to clear.
func TestARefusedScanDoesNotCountAsHavingHadTheNumber(t *testing.T) {
	b := newLinkBench(t)
	anns, bens := b.slot(t, b.ann, false), b.slot(t, b.ben, false)
	require.True(t, b.link(t, anns, linkPhone))
	inst := b.scan(t, bens, linkPhone)
	whatsapp.EventHook(context.Background(), inst, &events.PairSuccess{})
	whatsapp.EventHook(context.Background(), inst, &events.Connected{})
	require.Eventually(t, func() bool { inst.JID(); return inst.JID() == "" }, 6*time.Second, 10*time.Millisecond)
	_, had, err := b.rt.Store.OthersSlots(context.Background(), b.ann.ID, linkPhone)
	require.NoError(t, err)
	require.False(t, had)
}

// The first start of this release knows of no accepted link. The slot that has
// been in use with the number keeps it, whatever its device number.
func TestTheFirstStartKeepsTheSlotThatWasInUse(t *testing.T) {
	b := newLinkBench(t)
	bens, anns := b.slot(t, b.ben, true), b.slot(t, b.ann, false)
	b.device = 40
	require.True(t, b.link(t, anns, linkPhone))
	require.Eventually(t, func() bool { return b.accepted(t, anns) }, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, b.rt.Store.AcceptLink(context.Background(), anns, ""))
	b.device = 3
	b.scan(t, bens, linkPhone)
	b.restart(t)
	require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ann, anns).Link)
	require.Equal(t, domainDevice.LinkRefused, b.state(t, b.ben, bens).Link)
}

func (b *linkBench) accepted(t *testing.T, id string) bool {
	t.Helper()
	sl, err := b.rt.Store.SlotOf(context.Background(), id)
	require.NoError(t, err)
	return sl.AcceptedJID != ""
}

// Nor does a start log anybody out over a setting: least of all the number
// everyone signs in with.
func TestAStartNeverLogsOutTheSigninNumber(t *testing.T) {
	b := newLinkBench(t)
	signin := b.slot(t, b.ann, true)
	require.True(t, b.link(t, signin, linkPhone))
	require.Eventually(t, func() bool { return b.accepted(t, signin) }, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, b.rt.Store.SetSetting(context.Background(), store.SettingServiceDeviceID, signin, b.ann.ID))
	require.NoError(t, b.rt.Store.AcceptLink(context.Background(), signin, ""))
	b.restart(t)
	require.Equal(t, linkPhone+"@s.whatsapp.net", b.state(t, b.ann, signin).JID)
}

// Ben's slot has moved on to another number, but what he was sent on the first
// one is still his: Ann, who has that number now, must not delete it.
func TestSendOnlyLeavesTheMessagesOfAnEarlierHolderWhoMovedOn(t *testing.T) {
	b := newLinkBench(t)
	const next = "27825550178"
	bens := b.slot(t, b.ben, false)
	require.True(t, b.link(t, bens, linkPhone))
	b.message(t, "m1", linkPhone)
	require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ben), bens)))
	b.message(t, "m1", linkPhone) // a log out here clears them, one on the phone does not
	require.True(t, b.link(t, bens, next))

	anns := b.slot(t, b.ann, false)
	require.True(t, b.link(t, anns, linkPhone))
	require.NoError(t, b.rt.Devices.SetSendOnly(as(b.ann), anns, domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	require.True(t, b.sendOnly(t, anns))
	require.Equal(t, 1, b.kept(t, linkPhone))

	// The same when the slot was send only before it was linked.
	require.NoError(t, errOf(b.rt.Devices.LogoutDevice(as(b.ann), anns)))
	b.message(t, "m1", linkPhone)
	kept := b.kept(t, linkPhone)
	require.True(t, b.link(t, b.slot(t, b.ann, true), linkPhone))
	require.Equal(t, kept, b.kept(t, linkPhone))
}

// One row of the devices table that cannot be read: its owner sees the number
// as there and not connected, nothing can be done to it, everybody else goes
// on, and nobody else gets its number.
func TestASlotThatCannotBeReadIsNeitherGoneNorFree(t *testing.T) {
	b := newLinkBench(t)
	ctx := context.Background()
	bens, other, anns := b.slot(t, b.ben, false), b.slot(t, b.ben, false), b.slot(t, b.ann, false)
	require.True(t, b.link(t, bens, linkPhone))
	require.Eventually(t, func() bool { return b.accepted(t, bens) }, 3*time.Second, 10*time.Millisecond)
	_, err := b.db.Exec(`UPDATE devices SET created_at = NULL WHERE device_id = ?`, bens)
	require.NoError(t, err)
	sl, err := b.rt.Store.SlotOf(ctx, bens)
	require.NoError(t, err)
	b.restart(t)
	require.True(t, b.dm.IsHealthy())

	d := b.state(t, b.ben, bens)
	require.Equal(t, domainDevice.DeviceStateDisconnected, d.State)
	require.Equal(t, linkPhone, d.PhoneNumber)
	require.Equal(t, domainDevice.LinkLinked, d.Link)
	list, err := b.rt.Devices.ListDevices(as(b.ben))
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, domainDevice.LinkUnlinked, b.state(t, b.ben, other).Link)
	list, err = b.rt.Devices.ListDevices(as(b.ann))
	require.NoError(t, err)
	require.Len(t, list, 1)

	loading := func(err error) { t.Helper(); require.Equal(t, pkgError.ErrDevicesLoading, err) } // bare, or it is answered as a 500
	loading(errOf(b.rt.Devices.RemoveDevice(as(b.ben), bens)))
	loading(errOf(b.rt.Devices.LogoutDevice(as(b.ben), bens)))
	loading(b.rt.Devices.ReconnectDevice(as(b.ben), bens))
	loading(b.rt.Devices.SetSendOnly(as(b.ben), bens, domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	_, _, err = b.rt.Devices.GetStatus(as(b.ben), bens)
	loading(err)
	_, _, err = b.rt.Resolver.Resolve(as(b.ben), bens)
	loading(err)
	_, _, err = b.rt.Resolver.Resolve(as(b.ben), other)
	require.NoError(t, err)
	_, _, err = b.rt.Resolver.Resolve(as(b.ann), bens)
	require.ErrorIs(t, err, pkgError.ErrDeviceNotFound, "to anybody else it is not there")
	owner, err := b.rt.Store.OwnerOf(ctx, bens)
	require.NoError(t, err)
	require.Equal(t, b.ben.ID, owner)

	// Its number is not free, and its session is still there.
	require.False(t, b.link(t, anns, linkPhone))
	require.Contains(t, liveSlots(b.dm)(), owners.PairedDevice{ID: bens, JID: linkPhone + "@s.whatsapp.net"})

	_, err = b.db.Exec(`UPDATE devices SET created_at = CURRENT_TIMESTAMP WHERE device_id = ?`, bens)
	require.NoError(t, err)
	b.restart(t)
	require.Equal(t, sl.AcceptedJID, b.dm.LinkOf(bens))
	require.Equal(t, domainDevice.LinkLinked, b.state(t, b.ben, bens).Link)
}
