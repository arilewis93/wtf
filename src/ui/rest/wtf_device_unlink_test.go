package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

type unlinkUsecase struct {
	domainDevice.IDeviceUsecase
	confirmed bool
}

func (u unlinkUsecase) RemoveDevice(context.Context, string) (bool, error) { return u.confirmed, nil }
func (u unlinkUsecase) LogoutDevice(context.Context, string) (bool, error) { return u.confirmed, nil }

func TestUnlinkAnswersWhetherWhatsAppConfirmed(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		app := fiber.New()
		InitRestDevice(app, unlinkUsecase{confirmed: confirmed})
		for _, r := range [][2]string{{http.MethodDelete, "/devices/d_1"}, {http.MethodPost, "/devices/d_1/logout"}} {
			resp, err := app.Test(httptest.NewRequest(r[0], r[1], nil))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var body struct{ Results map[string]any }
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
			require.Equal(t, map[string]any{"device_id": "d_1", "whatsapp_logged_out": confirmed}, body.Results, r[1])
		}
	}
}
