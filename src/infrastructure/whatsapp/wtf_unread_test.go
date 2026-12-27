package whatsapp

import (
	"context"
	"testing"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// A row that cannot be read leaves its number out, but the number is neither
// gone nor logged out, and nobody else gets its session or its name.
func TestAnUnreadableSlotIsHeldBackNotGivenAway(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, adopt := range []bool{false, true} {
			ctx := context.Background()
			container := newTestSQLStore(t)
			ad := types.NewADJID("6281777000041", types.WhatsAppDomain, 28)
			number := ad.ToNonAD().String()
			require.NoError(t, newTestStoreDevice(container, ad, "x").Save(ctx))
			bad := &domainChatStorage.DeviceRecord{DeviceID: "d_bad", JID: number, ADJID: ad.String(), Unreadable: true}
			if legacy {
				bad.ADJID = ""
			}
			storage := &registryStubStorage{records: []*domainChatStorage.DeviceRecord{bad,
				{DeviceID: "d_free", CreatedAt: time.Now()}, nil}}
			saved := DisableOrphanSlotAdoption
			DisableOrphanSlotAdoption = !adopt
			m := NewDeviceManager(container, nil, storage)
			err := m.LoadExistingDevices(ctx)
			DisableOrphanSlotAdoption = saved
			require.NoError(t, err)
			require.True(t, m.IsHealthy())
			require.Nil(t, m.DefaultDevice(), "the one left may not be the one meant")
			require.False(t, m.NotReady())

			// Its session went to nobody.
			require.Len(t, m.ListDevices(), 1)
			free, ok := m.GetDevice("d_free")
			require.True(t, ok)
			require.Empty(t, free.JID())
			rows, err := container.GetAllDevices(ctx)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			for _, r := range storage.savedRecords {
				require.Equal(t, "d_free", r.DeviceID)
			}

			for _, id := range []string{"d_bad", number} {
				require.True(t, m.Unread(id), id)
				_, _, err = m.ResolveDevice(id)
				require.ErrorIs(t, err, pkgError.ErrDevicesLoading)
				_, err = m.CreateDevice(ctx, id)
				require.ErrorIs(t, err, pkgError.ErrDevicesLoading)
				_, err = m.EnsureClient(ctx, id)
				require.ErrorIs(t, err, pkgError.ErrDevicesLoading)
				require.ErrorIs(t, m.PurgeDevice(ctx, id), pkgError.ErrDevicesLoading)
				require.ErrorIs(t, m.LogoutDeviceKeepSlot(ctx, id), pkgError.ErrDevicesLoading)
				require.ErrorIs(t, m.SetSendOnly(id, false, domainChatStorage.SendOnlyScope{}), pkgError.ErrDevicesLoading)
				_, jid, err := m.SendOnlySetting(id)
				require.ErrorIs(t, err, pkgError.ErrDevicesLoading)
				require.Equal(t, number, jid)
			}
			if legacy {
				require.Equal(t, number, m.LinkOf("d_bad"))
			} else {
				require.Equal(t, ad.String(), m.LinkOf("d_bad"))
				require.True(t, m.companionClaimedByOther("d_free", ad.String()))
			}
			require.False(t, m.Unread("d_free"))
			require.False(t, m.Unread("d_none"))
			require.False(t, m.Unread(""))
			require.Len(t, m.UnreadDevices(), 1)

			// Repaired, it is back.
			bad.Unreadable = false
			require.NoError(t, m.LoadExistingDevices(ctx))
			require.False(t, m.Unread("d_bad"))
			inst, ok := m.GetDevice("d_bad")
			require.True(t, ok)
			require.Equal(t, ad.String(), inst.ADJID())
		}
	}
}

// A sibling on the same number must not take the held-back slot's session.
func TestALegacySlotDoesNotTakeAnUnreadableSiblingsSession(t *testing.T) {
	ctx := context.Background()
	container := newTestSQLStore(t)
	ad := types.NewADJID("6281777000042", types.WhatsAppDomain, 5)
	number := ad.ToNonAD().String()
	require.NoError(t, newTestStoreDevice(container, ad, "x").Save(ctx))
	m := NewDeviceManager(container, nil, &registryStubStorage{records: []*domainChatStorage.DeviceRecord{
		{DeviceID: "d_bad", JID: number, ADJID: ad.String(), Unreadable: true}, {DeviceID: "d_legacy", JID: number}}})
	require.NoError(t, m.LoadExistingDevices(ctx))
	legacy, ok := m.GetDevice("d_legacy")
	require.True(t, ok)
	require.Empty(t, legacy.ADJID())
}

// The first load can work half way: the slots are in, the store is not. The
// second then replaced each slot, and the client it had went on by itself, so
// that one number had two and each threw the other out.
func TestLoadingAgainKeepsTheClientOfASlot(t *testing.T) {
	ctx := context.Background()
	container := newTestSQLStore(t)
	ad := types.NewADJID("6281777000043", types.WhatsAppDomain, 5)
	row := newTestStoreDevice(container, ad, "x")
	require.NoError(t, row.Save(ctx))
	storage := &registryStubStorage{records: []*domainChatStorage.DeviceRecord{
		{DeviceID: "d_slot", DisplayName: "Ari", JID: ad.ToNonAD().String(), ADJID: ad.String(), CreatedAt: time.Now()}}}
	m := NewDeviceManager(container, nil, storage)
	first := whatsmeow.NewClient(row, nil)
	started := NewDeviceInstance(ad.String(), first, nil) // as InitWaCLI does
	m.EnsureDefault(started)

	broken, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, m.LoadExistingDevices(broken))
	inst, ok := m.GetDevice("d_slot")
	require.True(t, ok)
	require.Same(t, first, inst.GetClient())
	unlinked := ""
	inst.SetOnLoggedOut(func(id string) { unlinked = id })
	inst.rememberSendOnly(true)

	require.NoError(t, m.LoadExistingDevices(ctx))
	again, ok := m.GetDevice("d_slot")
	require.True(t, ok)
	require.Same(t, first, again.GetClient())
	require.Len(t, m.ListDevices(), 1)
	require.Same(t, again, m.CurrentInstanceFor(started, first), "events of the client reach the slot")
	again.TriggerLoggedOut()
	require.Equal(t, "d_slot", unlinked)
	require.True(t, again.sendOnly.Load().on)

	got, err := m.EnsureClient(ctx, "d_slot")
	require.NoError(t, err)
	require.Same(t, first, got.GetClient(), "no second client for the number")
}
