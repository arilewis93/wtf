package mcpauth

import (
	"context"
	"testing"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sendOnlyDevices adds the setting to the parity environment's devices, which
// have no chat storage; "d_alice" has something stored.
type sendOnlyDevices struct {
	domainDevice.IDeviceUsecase
	on map[string]bool
}

func (s sendOnlyDevices) SetSendOnly(_ context.Context, id string, ch domainDevice.SendOnlyChange) error {
	if ch.On && id == "d_alice" && !ch.ConfirmDelete {
		return pkgError.ErrSendOnlyConfirmDelete
	}
	s.on[id] = ch.On
	return nil
}
func (s sendOnlyDevices) GetDevice(ctx context.Context, id string) (*domainDevice.Device, error) {
	d, err := s.IDeviceUsecase.GetDevice(ctx, id)
	if d != nil {
		d.SendOnly = s.on[d.ID]
	}
	return d, err
}
func (s sendOnlyDevices) ListDevices(ctx context.Context) ([]domainDevice.Device, error) {
	list, err := s.IDeviceUsecase.ListDevices(ctx)
	for i := range list {
		list[i].SendOnly = s.on[list[i].ID]
	}
	return list, err
}

func TestSendOnlyToolAsksThenChangesAndIsReported(t *testing.T) {
	e := newParityEnv(t)
	set := sendOnlyDevices{IDeviceUsecase: e.hooks.IDeviceUsecase, on: map[string]bool{}}
	e.hooks.IDeviceUsecase = set

	text := e.refused(e.aliceKey, SetSendOnlyTool, map[string]any{"device_id": "d_alice", "send_only": true})
	assert.Contains(t, text, "Nothing has changed yet")
	assert.Contains(t, text, "confirm_delete")
	assert.False(t, set.on["d_alice"])
	e.refused(e.aliceKey, SetSendOnlyTool, map[string]any{"device_id": "d_alice"}) // no guess
	assert.Contains(t, e.refused(e.aliceKey, LinkNumberTool, map[string]any{"device_id": "d_alice", "send_only": true}), SetSendOnlyTool)

	e.okCall(e.aliceKey, SetSendOnlyTool, map[string]any{"device_id": "d_alice", "send_only": true, "confirm_delete": true})
	assert.True(t, set.on["d_alice"])
	assert.Contains(t, e.okCall(e.aliceKey, MyDevicesTool, nil), `"send_only":true`)
	assert.Contains(t, e.okCall(e.aliceKey, NumberStatusTool, map[string]any{"device_id": "d_alice"}), `"send_only":true`)
	assert.Contains(t, e.okCall(e.aliceKey, NumberStatusTool, map[string]any{"device_id": "d_spare"}), `"send_only":false`)

	assert.Equal(t, deviceNotFoundMessage, e.refused(e.bobKey, SetSendOnlyTool, map[string]any{"device_id": "d_alice", "send_only": false}))
	assert.True(t, set.on["d_alice"])

	// The sign-in number, both ways round.
	e.okCall(e.adminKey, SetSendOnlyTool, map[string]any{"device_id": "d_admin", "send_only": true})
	assert.Contains(t, e.refused(e.adminKey, AdminSetSigninNumberTool, map[string]any{"device_id": "d_admin"}), "send only")
	e.okCall(e.adminKey, SetSendOnlyTool, map[string]any{"device_id": "d_admin", "send_only": false})
	require.NoError(t, e.st.SetSetting(context.Background(), store.SettingServiceDeviceID, "d_admin", e.admin.ID))
	assert.Contains(t, e.refused(e.adminKey, SetSendOnlyTool, map[string]any{"device_id": "d_admin", "send_only": true}), "sign-in number")
}

// A number linked from chat is send only before its code is made: the slot
// has the setting even though making the code fails here.
func TestLinkNumberToolTakesSendOnly(t *testing.T) {
	e := newParityEnv(t)
	set := sendOnlyDevices{IDeviceUsecase: e.hooks.IDeviceUsecase, on: map[string]bool{}}
	e.hooks.IDeviceUsecase = set
	ctx := context.Background()
	u, _ := e.user("+27825550133")
	key, _, err := e.st.CreateAPIKey(ctx, u.ID, "laptop")
	require.NoError(t, err)
	e.call(key, LinkNumberTool, map[string]any{"send_only": true, "phone": "+27825550133"})
	ids, err := e.st.DevicesOf(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, ids, 1)
	assert.True(t, set.on[ids[0]])
}
