package usecase

import (
	"testing"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/stretchr/testify/require"
)

// JoynUs compares the state with these words.
func TestALinkedConnectedDeviceIsExactlyLoggedIn(t *testing.T) {
	require.Equal(t, domainDevice.DeviceState("logged_in"), whatsapp.ClientState(true, true))
	require.Equal(t, domainDevice.DeviceState("connected"), whatsapp.ClientState(true, false))
	require.Equal(t, domainDevice.DeviceState("disconnected"), whatsapp.ClientState(false, false))
	// WhatsApp's library keeps "logged in" when the socket drops and it is
	// reconnecting: is_connected on the status says whether it is up now.
	require.Equal(t, domainDevice.DeviceState("logged_in"), whatsapp.ClientState(false, true))
}
