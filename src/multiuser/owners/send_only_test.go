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
	x := &sendOnlyBench{st: st, repo: repo, m: m, media: t.TempDir(),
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
	n, err := x.repo.CountDeviceContent(id)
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
	n, err := x.repo.CountDeviceContent("d_a1", aliceJID)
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
