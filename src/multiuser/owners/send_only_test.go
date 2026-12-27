package owners

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/auth"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/usecase"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// sendOnlyBench is the owner-scoped usecase over the real device usecase, the
// real manager and a real chat storage: a owns d_a1 and d_a2, b owns d_b1.
type sendOnlyBench struct {
	st    *store.Store
	db    *sql.DB
	repo  domainChatStorage.IChatStorageRepository
	m     *whatsapp.DeviceManager
	svc   domainDevice.IDeviceUsecase
	media string
	a, b  context.Context
}

const aliceJID, aliceSecondJID, bobJID = "27820000001@s.whatsapp.net", "27820000002@s.whatsapp.net", "27820000003@s.whatsapp.net"

func newSendOnlyBench(t *testing.T) *sendOnlyBench {
	t.Helper()
	st, _, a, b := fixture(t)
	db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := chatstorage.NewStorageRepository(db)
	require.NoError(t, repo.InitializeSchema())
	m := whatsapp.NewDeviceManager(nil, nil, repo)
	x := &sendOnlyBench{st: st, db: db, repo: repo, m: m, media: t.TempDir(),
		a: auth.WithUser(context.Background(), a), b: auth.WithUser(context.Background(), b)}
	for id, jid := range map[string]string{"d_a1": aliceJID, "d_a2": aliceSecondJID, "d_b1": bobJID} {
		full, err := types.ParseJID(jid)
		require.NoError(t, err)
		m.AddDevice(whatsapp.NewDeviceInstance(id, &whatsmeow.Client{Store: &waStore.Device{ID: &full}}, repo))
		require.NoError(t, repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: id, JID: jid}))
	}
	x.svc = NewScopedDevicesCapped(usecase.NewDeviceService(m, nil), st, nil, x.media)
	return x
}

func (x *sendOnlyBench) keep(t *testing.T, deviceID, jid string) {
	t.Helper()
	require.NoError(t, x.repo.StoreMessage(&domainChatStorage.Message{ID: "m1", ChatJID: "27839990000@s.whatsapp.net", DeviceID: jid,
		Sender: jid, Content: "hello", Timestamp: time.Now()}))
	require.NoError(t, os.MkdirAll(filepath.Join(x.media, deviceID, "chat"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(x.media, deviceID, "chat", "a.jpg"), []byte("x"), 0o600))
}

func (x *sendOnlyBench) stored(t *testing.T, id string) int64 {
	t.Helper()
	n, err := x.repo.CountDeviceContent(id, domainChatStorage.SendOnlyScope{})
	require.NoError(t, err)
	return n
}

func (x *sendOnlyBench) isOn(t *testing.T, ctx context.Context, id string) bool {
	t.Helper()
	d, err := x.svc.GetDevice(ctx, id)
	require.NoError(t, err)
	list, err := x.svc.ListDevices(ctx)
	require.NoError(t, err)
	for _, l := range list {
		if l.ID == id {
			require.Equal(t, d.SendOnly, l.SendOnly, "the list and the detail disagree")
		}
	}
	return d.SendOnly
}

func TestSendOnlyAsksBeforeDeletingThenClearsOnlyThatNumber(t *testing.T) {
	x := newSendOnlyBench(t)
	x.keep(t, "d_a1", aliceJID)
	x.keep(t, "d_a2", aliceSecondJID)
	x.keep(t, "d_b1", bobJID)

	err := x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true})
	require.ErrorIs(t, err, pkgError.ErrSendOnlyConfirmDelete)
	require.False(t, x.isOn(t, x.a, "d_a1"))
	require.NotZero(t, x.stored(t, "d_a1"))

	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	require.True(t, x.isOn(t, x.a, "d_a1"))
	require.Zero(t, x.stored(t, "d_a1"))
	require.NoDirExists(t, filepath.Join(x.media, "d_a1"))
	for _, id := range []string{"d_a2", "d_b1"} {
		require.NotZero(t, x.stored(t, id), id)
		require.FileExists(t, filepath.Join(x.media, id, "chat", "a.jpg"))
	}
	require.False(t, x.isOn(t, x.a, "d_a2"))
	require.False(t, x.isOn(t, x.b, "d_b1"))

	// Off needs no confirmation.
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{}))
	require.False(t, x.isOn(t, x.a, "d_a1"))
}

func TestSendOnlyAsksWhenOnlyMediaIsLeft(t *testing.T) {
	x := newSendOnlyBench(t)
	require.NoError(t, os.MkdirAll(filepath.Join(x.media, "d_a1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(x.media, "d_a1", "a.jpg"), []byte("x"), 0o600))
	require.ErrorIs(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true}), pkgError.ErrSendOnlyConfirmDelete)
}

// A number that signed out left its messages behind under its number.
func TestSendOnlyClearsASignedOutNumbersMessages(t *testing.T) {
	x := newSendOnlyBench(t)
	x.keep(t, "d_a1", aliceJID)
	require.NoError(t, x.st.MarkSignedOut(context.Background(), "d_a1", "27820000001", ""))
	inst := whatsapp.NewDeviceInstance("d_a1", nil, x.repo)
	x.m.AddDevice(inst)
	require.NoError(t, x.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_a1"}))
	require.NoError(t, os.RemoveAll(filepath.Join(x.media, "d_a1")))

	require.ErrorIs(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true}), pkgError.ErrSendOnlyConfirmDelete)
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	n, err := x.repo.CountDeviceContent("d_a1", domainChatStorage.SendOnlyScope{FormerKeys: []string{aliceJID}})
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSendOnlyCannotBeReadOrChangedByAnotherUser(t *testing.T) {
	x := newSendOnlyBench(t)
	x.keep(t, "d_a1", aliceJID)
	on := domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}
	require.ErrorIs(t, x.svc.SetSendOnly(x.b, "d_a1", on), pkgError.ErrDeviceNotFound)
	require.ErrorIs(t, x.svc.SetSendOnly(context.Background(), "d_a1", on), pkgError.ErrDeviceNotFound)
	require.False(t, x.isOn(t, x.a, "d_a1"))
	require.NotZero(t, x.stored(t, "d_a1"))

	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", on))
	_, err := x.svc.GetDevice(x.b, "d_a1")
	require.ErrorIs(t, err, pkgError.ErrDeviceNotFound)
	require.ErrorIs(t, x.svc.SetSendOnly(x.b, "d_a1", domainDevice.SendOnlyChange{}), pkgError.ErrDeviceNotFound)
	require.True(t, x.isOn(t, x.a, "d_a1"))
}

func TestTheSigninNumberCannotBeSendOnly(t *testing.T) {
	x := newSendOnlyBench(t)
	require.NoError(t, x.st.SetSetting(context.Background(), store.SettingServiceDeviceID, "d_a1", "test"))
	on := domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}
	require.ErrorIs(t, x.svc.SetSendOnly(x.a, "d_a1", on), pkgError.ErrSendOnlyServiceNumber)
	require.False(t, x.isOn(t, x.a, "d_a1"))
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a2", on), "the owner's other number is free to")
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a2", domainDevice.SendOnlyChange{}))

	// The same number linked a second time is the sign-in number too.
	for _, id := range []string{"d_a1", "d_a2"} {
		require.NoError(t, x.st.RecordIdentity(context.Background(), id, "27820000001", ""))
	}
	require.ErrorIs(t, x.svc.SetSendOnly(x.a, "d_a2", on), pkgError.ErrSendOnlyServiceNumber)
}

func TestNewSendOnlyNumberIsSendOnlyBeforeItsCallerHasTheID(t *testing.T) {
	x := newSendOnlyBench(t)
	u, err := x.st.CreateUser(context.Background(), "+27825550177")
	require.NoError(t, err)
	ctx := auth.WithUser(context.Background(), u)
	dev, err := domainDevice.AddSendOnly(ctx, x.svc, "", nil)
	require.NoError(t, err)
	require.True(t, dev.SendOnly)
	require.True(t, x.isOn(t, ctx, dev.ID))
	rec, err := x.repo.GetDeviceRecord(dev.ID)
	require.NoError(t, err)
	require.True(t, rec.SendOnly)
}

// refusingInner cannot save the setting.
type refusingInner struct{ innerStub }

func (s *refusingInner) SetSendOnly(context.Context, string, domainDevice.SendOnlyChange) error {
	return sql.ErrConnDone
}

func TestANumberThatCannotBeMadeSendOnlyIsNotAdded(t *testing.T) {
	st, _, _, _ := fixture(t)
	u, err := st.CreateUser(context.Background(), "+27825550177")
	require.NoError(t, err)
	inner := &refusingInner{}
	_, err = domainDevice.AddSendOnly(auth.WithUser(context.Background(), u), NewScopedDevices(inner, st), "", nil)
	require.ErrorIs(t, err, sql.ErrConnDone)
	require.Equal(t, inner.added, inner.removed)
	ids, err := st.DevicesOf(context.Background(), u.ID)
	require.NoError(t, err)
	require.Empty(t, ids)
}

// The QR code on screen is a file in the number's media folder too. It is not
// a message: ticking the box must neither ask about deleting nor remove it.
func TestSendOnlyLeavesTheQRCodeOnScreen(t *testing.T) {
	x := newSendOnlyBench(t)
	qr := filepath.Join(x.media, "d_a1", "qrcode", "scan-qr-1.png")
	require.NoError(t, os.MkdirAll(filepath.Dir(qr), 0o755))
	require.NoError(t, os.WriteFile(qr, []byte("x"), 0o600))
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true}))
	require.True(t, x.isOn(t, x.a, "d_a1"))
	require.FileExists(t, qr)

	x.keep(t, "d_a1", aliceJID)
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	require.NoDirExists(t, filepath.Join(x.media, "d_a1", "chat"))
	require.FileExists(t, qr)
}

// A phone number can pass from one account to another. Once Bob has had
// Alice's old number, what is stored under it may be Bob's, signed out or not.
func TestSendOnlyNeverClearsANumberAnotherUserHasHad(t *testing.T) {
	x := newSendOnlyBench(t)
	ctx := context.Background()
	for _, id := range []string{"d_a1", "d_b1"} {
		require.NoError(t, x.st.MarkSignedOut(ctx, id, "27820000001", ""))
		x.m.AddDevice(whatsapp.NewDeviceInstance(id, nil, x.repo)) // saves it with no number
	}
	x.keep(t, "d_b1", aliceJID)
	// Not asked either: the question would tell Alice that Bob has messages.
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true}))
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	n, err := x.repo.CountDeviceContent("d_b1", domainChatStorage.SendOnlyScope{FormerKeys: []string{aliceJID}})
	require.NoError(t, err)
	require.NotZero(t, n)
	require.FileExists(t, filepath.Join(x.media, "d_b1", "chat", "a.jpg"))
}

// For the moment before a duplicate link is refused, two users' slots hold one
// number. Neither may clear the other's messages or flip the other's setting.
func TestSendOnlyIsRefusedWhileTheNumberIsAlsoAnotherUsers(t *testing.T) {
	x := newSendOnlyBench(t)
	full, err := types.ParseJID(aliceJID)
	require.NoError(t, err)
	x.m.AddDevice(whatsapp.NewDeviceInstance("d_b1", &whatsmeow.Client{Store: &waStore.Device{ID: &full}}, x.repo))
	x.keep(t, "d_a1", aliceJID)

	for _, ch := range []domainDevice.SendOnlyChange{{On: true}, {On: true, ConfirmDelete: true}, {}} {
		require.ErrorIs(t, x.svc.SetSendOnly(x.b, "d_b1", ch), pkgError.ErrSendOnlyNumberInUse)
	}
	require.False(t, x.isOn(t, x.a, "d_a1"))
	require.NotZero(t, x.stored(t, "d_a1"))
	rec, err := x.repo.GetDeviceRecord("d_b1")
	require.NoError(t, err)
	require.False(t, rec.SendOnly, "a refused change is not half made")

	// The same number twice in one account is one setting.
	x.m.AddDevice(whatsapp.NewDeviceInstance("d_a2", &whatsmeow.Client{Store: &waStore.Device{ID: &full}}, x.repo))
	x.m.AddDevice(whatsapp.NewDeviceInstance("d_b1", nil, x.repo))
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a2", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	require.True(t, x.isOn(t, x.a, "d_a1"))
}

// Making a number send only and choosing the sign-in number each check what
// the other writes, so neither may run while the other does.
func TestSetSendOnlyWaitsForTheSigninNumberToBeChosen(t *testing.T) {
	x := newSendOnlyBench(t)
	SigninNumberMu.Lock()
	done := make(chan error, 1)
	go func() { done <- x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true}) }()
	select {
	case <-done:
		SigninNumberMu.Unlock()
		t.Fatal("changed while the sign-in number was being chosen")
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, x.st.SetSetting(context.Background(), store.SettingServiceDeviceID, "d_a1", ""))
	SigninNumberMu.Unlock()
	require.ErrorIs(t, <-done, pkgError.ErrSendOnlyServiceNumber)
	require.False(t, x.isOn(t, x.a, "d_a1"))
}

// settleBench lets a test say what storage answers for each slot; an entry of
// numbers with no JID is a slot that is signed out.
func settleBench(t *testing.T) (x *sendOnlyBench, scoped *ScopedDevices, broken map[string]error) {
	x, broken = newSendOnlyBench(t), map[string]error{}
	scoped = x.svc.(*ScopedDevices)
	scoped.Setting = func(id string) (bool, string, error) {
		if err := broken[id]; err != nil {
			return false, "", err
		}
		return x.m.SendOnlySetting(id)
	}
	return x, scoped, broken
}

func (x *sendOnlyBench) signOut(t *testing.T, id, phone string, sendOnly bool) {
	t.Helper()
	x.m.RemoveDevice(id)
	x.m.AddDevice(whatsapp.NewDeviceInstance(id, nil, x.repo))
	require.NoError(t, x.repo.DeleteDeviceRecord(id))
	require.NoError(t, x.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: id}))
	require.NoError(t, x.repo.SetDeviceSendOnly(id, sendOnly, domainChatStorage.SendOnlyScope{}))
	require.NoError(t, x.st.RecordIdentity(context.Background(), id, phone, ""))
}

// A signed-out slot of the same number that is still marked send only is old
// news to a link that is up, or to one the account's other live link answers for.
func TestAnOldSignedOutSlotDoesNotChangeALiveLink(t *testing.T) {
	x, scoped, _ := settleBench(t)
	x.signOut(t, "d_a2", "27820000001", true)
	x.keep(t, "d_a1", aliceJID)
	require.NoError(t, scoped.CheckLinks(context.Background(), &fakePairs{devices: []PairedDevice{{ID: "d_a1", JID: aliceJID}}}))
	require.False(t, x.isOn(t, x.a, "d_a1"))
	require.NotZero(t, x.stored(t, "d_a1"))

	full, err := types.ParseJID(aliceJID)
	require.NoError(t, err)
	require.NoError(t, x.st.SetOwner(context.Background(), "d_a3", callerID(x.a)))
	x.m.AddDevice(whatsapp.NewDeviceInstance("d_a3", &whatsmeow.Client{Store: &waStore.Device{ID: &full}}, x.repo))
	require.NoError(t, x.repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: "d_a3", JID: aliceJID}))
	require.NoError(t, scoped.SettleLink(context.Background(), "d_a3", false))
	require.False(t, x.isOn(t, x.a, "d_a3"))
	require.NotZero(t, x.stored(t, "d_a1"))
	x.m.RemoveDevice("d_a3")
	require.NoError(t, x.repo.DeleteDeviceRecord("d_a3"))

	// With no live link to answer for it, the new one takes it over.
	require.NoError(t, scoped.SettleLink(context.Background(), "d_a1", false))
	require.True(t, x.isOn(t, x.a, "d_a1"))
}

// A setting that cannot be read is an error for the caller to refuse the link
// on. It is never taken for "send only", which would delete what is stored.
func TestALinkIsNotSettledOnASettingThatCannotBeRead(t *testing.T) {
	x, scoped, broken := settleBench(t)
	x.signOut(t, "d_a2", "27820000001", true)
	x.keep(t, "d_a1", aliceJID)
	for _, id := range []string{"d_a1", "d_a2"} {
		broken[id] = sql.ErrConnDone
		require.ErrorIs(t, scoped.SettleLink(context.Background(), "d_a1", false), sql.ErrConnDone, id)
		require.False(t, x.isOn(t, x.a, "d_a1"))
		require.NotZero(t, x.stored(t, "d_a1"))
		delete(broken, id)
	}
}

// Rows and files kept under the account's other slots of the number go too.
func TestSendOnlyClearsTheAccountsOtherSlotsOfTheNumber(t *testing.T) {
	x, _, _ := settleBench(t)
	x.signOut(t, "d_a2", "27820000001", false)
	x.keep(t, "d_a2", "d_a2") // kept under the slot id, before a number was known
	x.keep(t, "d_b1", bobJID)
	err := x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true})
	require.ErrorIs(t, err, pkgError.ErrSendOnlyConfirmDelete)
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	n, err := x.repo.CountDeviceContent("d_a2", domainChatStorage.SendOnlyScope{})
	require.NoError(t, err)
	require.Zero(t, n)
	require.NoDirExists(t, filepath.Join(x.media, "d_a2"))
	require.True(t, x.isOn(t, x.a, "d_a2"))
	require.NotZero(t, x.stored(t, "d_b1"))
	require.FileExists(t, filepath.Join(x.media, "d_b1", "chat", "a.jpg"))

	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: false}))
	require.False(t, x.isOn(t, x.a, "d_a2"), "it would bring the setting back at the next link")
}

func callerID(ctx context.Context) string {
	u, _ := auth.UserFrom(ctx)
	return u.ID
}

// Linked now by Alice, but Bob had the number before: what is stored under it
// may be his, so turning it on leaves it, as linking in a send-only slot does.
func TestTurningOnSendOnlyLeavesWhatAPreviousAccountStored(t *testing.T) {
	x, scoped, _ := settleBench(t) // d_a1 is linked; its number is not in the accounts yet
	scoped.LinkOf = x.m.LinkOf
	require.NoError(t, x.st.MarkSignedOut(context.Background(), "d_b1", "27820000001", ""))
	x.m.AddDevice(whatsapp.NewDeviceInstance("d_b1", nil, x.repo))
	x.keep(t, "d_b1", aliceJID)
	require.NoError(t, x.svc.SetSendOnly(x.a, "d_a1", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	require.True(t, x.isOn(t, x.a, "d_a1"))
	var rows int64
	require.NoError(t, x.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE device_id = ?`, aliceJID).Scan(&rows))
	require.EqualValues(t, 1, rows)
}
