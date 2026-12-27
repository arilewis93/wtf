package rest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatwoot"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/rest/middleware"
	"github.com/gofiber/fiber/v3"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// sendOnlyUsecase keeps one slot's setting, and has something stored for it.
type sendOnlyUsecase struct {
	addDeviceStubUsecase
	on, stored bool
	fail       error
	removed    string
}

func (s *sendOnlyUsecase) SetSendOnly(_ context.Context, id string, ch domainDevice.SendOnlyChange) error {
	if s.fail != nil {
		return s.fail
	}
	if id != "dev1" {
		return pkgError.ErrDeviceNotFound
	}
	if ch.On && s.stored && !ch.ConfirmDelete {
		return pkgError.ErrSendOnlyConfirmDelete
	}
	s.on = ch.On
	return nil
}
func (s *sendOnlyUsecase) GetDevice(_ context.Context, id string) (*domainDevice.Device, error) {
	return &domainDevice.Device{ID: id, SendOnly: s.on}, nil
}
func (s *sendOnlyUsecase) GetStatus(context.Context, string) (bool, bool, error) {
	return true, true, nil
}
func (s *sendOnlyUsecase) RemoveDevice(_ context.Context, id string) (bool, error) {
	s.removed = id
	return false, nil
}

func callDevices(t *testing.T, svc domainDevice.IDeviceUsecase, method, path, body string) (int, string, map[string]any) {
	t.Helper()
	app := fiber.New()
	app.Use(middleware.Recovery())
	InitRestDevice(app, svc)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var out struct {
		Code    string         `json:"code"`
		Results map[string]any `json:"results"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return resp.StatusCode, out.Code, out.Results
}

func TestAddDeviceTakesSendOnly(t *testing.T) {
	svc := &sendOnlyUsecase{}
	status, _, got := callDevices(t, svc, http.MethodPost, "/devices", `{"device_id":"dev1","send_only":true}`)
	require.Equal(t, 200, status)
	require.Equal(t, true, got["send_only"])
	require.True(t, svc.on)

	svc = &sendOnlyUsecase{}
	_, _, got = callDevices(t, svc, http.MethodPost, "/devices", `{"device_id":"dev1"}`)
	require.Equal(t, false, got["send_only"])
	require.False(t, svc.on)

	svc = &sendOnlyUsecase{fail: errors.New("disk full")}
	status, _, _ = callDevices(t, svc, http.MethodPost, "/devices", `{"device_id":"dev1","send_only":true}`)
	require.Equal(t, 500, status)
	require.Equal(t, "dev1", svc.removed, "a slot that would store is not left behind")
}

func TestSendOnlyIsChangedAndReported(t *testing.T) {
	svc := &sendOnlyUsecase{stored: true}
	status, code, _ := callDevices(t, svc, http.MethodPut, "/devices/dev1/send-only", `{"send_only":true}`)
	require.Equal(t, 409, status)
	require.Equal(t, "SEND_ONLY_CONFIRM_DELETE", code)
	require.False(t, svc.on)

	status, code, got := callDevices(t, svc, http.MethodPut, "/devices/dev1/send-only", `{"send_only":true,"confirm_delete":true}`)
	require.Equal(t, 200, status)
	require.Equal(t, "SUCCESS", code)
	require.Equal(t, map[string]any{"device_id": "dev1", "send_only": true}, got)
	for _, path := range []string{"/devices/dev1", "/devices/dev1/status"} {
		_, _, got = callDevices(t, svc, http.MethodGet, path, "")
		require.Equal(t, true, got["send_only"], path)
	}

	status, _, _ = callDevices(t, svc, http.MethodPut, "/devices/dev1/send-only", `{"send_only":false}`)
	require.Equal(t, 200, status)
	require.False(t, svc.on)

	// A missing or misspelled field must not read as "turn it off".
	svc.on = true
	for _, body := range []string{`{}`, `{"sendonly":false}`, `nope`} {
		status, code, _ = callDevices(t, svc, http.MethodPut, "/devices/dev1/send-only", body)
		require.Equal(t, 400, status, body)
		require.Equal(t, "BAD_REQUEST", code, body)
	}
	require.True(t, svc.on)

	status, code, _ = callDevices(t, svc, http.MethodPut, "/devices/other/send-only", `{"send_only":true}`)
	require.Equal(t, 404, status)
	require.Equal(t, "NOT_FOUND", code)
}

// Copying history to Chatwoot reads what is stored: a send-only number is told
// so, not that a sync of nothing has started.
func TestChatwootHistorySyncRefusesASendOnlyNumber(t *testing.T) {
	db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := chatstorage.NewStorageRepository(db)
	require.NoError(t, repo.InitializeSchema())
	dm := whatsapp.NewDeviceManager(nil, nil, repo)
	dm.AddDevice(whatsapp.NewDeviceInstance("dev1", nil, repo))
	chatwoot.InitClientRegistry(repo)
	t.Cleanup(func() { chatwoot.InitClientRegistry(nil) })
	app := fiber.New()
	app.Use(middleware.Recovery())
	h := &ChatwootHandler{DeviceManager: dm, ChatStorageRepo: repo}
	app.Post("/chatwoot/sync", h.SyncHistory)

	_, body := doJSON(t, app, http.MethodPost, "/chatwoot/sync", `{"device_id":"dev1"}`)
	require.Contains(t, body, "CHATWOOT_NOT_CONFIGURED")
	require.NoError(t, dm.SetSendOnly("dev1", true, domainChatStorage.SendOnlyScope{}))
	resp, body := doJSON(t, app, http.MethodPost, "/chatwoot/sync", `{"device_id":"dev1"}`)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Contains(t, body, `"SEND_ONLY"`)
}

// Which number a Chatwoot webhook is for is only known once it is parsed, so
// its text stays out of the log for every number.
func TestChatwootWebhookTextIsNotLogged(t *testing.T) {
	chatwoot.InitClientRegistry(nil)
	t.Cleanup(func() { chatwoot.InitClientRegistry(nil) })
	var logs bytes.Buffer
	oldLevel, oldOut := logrus.GetLevel(), logrus.StandardLogger().Out
	logrus.SetLevel(logrus.DebugLevel)
	logrus.SetOutput(&logs)
	t.Cleanup(func() { logrus.SetLevel(oldLevel); logrus.SetOutput(oldOut) })

	app := fiber.New()
	app.Post("/chatwoot/webhook", (&ChatwootHandler{ChatStorageRepo: &deviceWebhookTestRepo{count: 2}}).HandleWebhook)
	req := httptest.NewRequest(http.MethodPost, "/chatwoot/webhook", strings.NewReader(
		`{"event":"message_created","message_type":"outgoing","account":{"id":1},"conversation":{"id":5,"inbox_id":9},"content":"private words"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, logs.String(), "Chatwoot Webhook")
	require.NotContains(t, logs.String(), "private words")
}
