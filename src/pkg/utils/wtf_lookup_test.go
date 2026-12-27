package utils

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// A lookup that WhatsApp did not answer says nothing about the number.
func TestAFailedLookupIsNotNotOnWhatsApp(t *testing.T) {
	savedAsk, savedOn := askIsOnWhatsApp, config.WhatsappAccountValidation
	t.Cleanup(func() { askIsOnWhatsApp, config.WhatsappAccountValidation = savedAsk, savedOn })
	config.WhatsappAccountValidation = true
	const jid = "27825550199@s.whatsapp.net"
	answer := func(on []types.IsOnWhatsAppResponse, err error) {
		askIsOnWhatsApp = func(*whatsmeow.Client, context.Context, []string) ([]types.IsOnWhatsAppResponse, error) {
			return on, err
		}
	}

	answer(nil, errors.New("timed out"))
	_, err := IsOnWhatsapp(nil, jid)
	require.ErrorIs(t, err, pkgError.ErrLookupFailed)
	_, err = validateLoggedInJid(nil, jid)
	var generic pkgError.GenericError
	require.ErrorAs(t, err, &generic)
	require.Equal(t, "LOOKUP_FAILED", generic.ErrCode())
	require.Equal(t, http.StatusBadGateway, generic.StatusCode())
	require.NotContains(t, err.Error(), "not on")

	answer([]types.IsOnWhatsAppResponse{{IsIn: false}}, nil)
	on, err := IsOnWhatsapp(nil, jid)
	require.NoError(t, err)
	require.False(t, on)
	_, err = validateLoggedInJid(nil, jid)
	require.IsType(t, pkgError.InvalidJID(""), err, "WhatsApp did answer: it is not there")

	answer([]types.IsOnWhatsAppResponse{{IsIn: true}}, nil)
	got, err := validateLoggedInJid(nil, jid)
	require.NoError(t, err)
	require.Equal(t, jid, got.String())

	// A group is never looked up.
	answer(nil, errors.New("timed out"))
	on, err = IsOnWhatsapp(nil, "123456789012345678@g.us")
	require.NoError(t, err)
	require.True(t, on)
}
