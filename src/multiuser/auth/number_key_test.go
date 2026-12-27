package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

// If the gate were ever left out, a one-number key would be worth nothing: the
// scope gate behind it refuses it, and its user is no admin.
func TestAOneNumberKeyIsWorthNothingWithoutItsGate(t *testing.T) {
	_, m, st := setup(t)
	ctx := context.Background()
	m.cfg.Superadmins = map[string]bool{"+27825550188": true}
	u, err := st.CreateUser(ctx, "+27825550188")
	require.NoError(t, err)
	require.NoError(t, st.SetOwner(ctx, "d_1", u.ID))
	require.NoError(t, st.RecordIdentity(ctx, "d_1", "27825550188", ""))
	raw, _, err := st.CreateNumberAPIKey(ctx, u.ID, "JoynUs", "d_1")
	require.NoError(t, err)
	require.True(t, m.IsSuperadmin(u))
	byKey, _, err := st.UserByAPIKey(ctx, raw)
	require.NoError(t, err)
	require.False(t, m.IsSuperadmin(byKey))

	for _, scope := range []string{store.ScopeNumber, store.ScopeProvisioning, "invented later"} {
		require.True(t, ScopeIsRestricted(scope), scope)
	}
	require.False(t, ScopeIsRestricted(store.ScopeFull))

	app := fiber.New()
	app.Use(m.APIKey(), m.RequireAPI(), m.RefuseProvisioningScope())
	app.Get("/devices", func(c fiber.Ctx) error { return c.SendString("in") })
	req := httptest.NewRequest(http.MethodGet, "/devices", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}
