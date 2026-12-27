package usecase

import (
	"context"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

// A client that is not connected cannot ask WhatsApp anything.
func TestCheckingANumberWithoutAnAnswerIsAnError(t *testing.T) {
	client := whatsmeow.NewClient(&store.Device{}, nil)
	_, err := lookUpNumber(client, "27825550199")
	require.ErrorIs(t, err, pkgError.ErrLookupFailed)

	ctx := whatsapp.ContextWithDevice(context.Background(), whatsapp.NewDeviceInstance("d_1", client, nil))
	_, err = serviceGroup{}.participantToJID(ctx, []string{"27825550199"})
	require.ErrorIs(t, err, pkgError.ErrLookupFailed)
}
