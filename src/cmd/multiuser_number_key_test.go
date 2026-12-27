package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	domainSend "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/send"
	domainUser "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/user"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	uimcp "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// sentFrom records which number each send and lookup really used.
type sentFrom struct {
	domainSend.ISendUsecase
	devices []string
}

func (s *sentFrom) note(ctx context.Context) {
	id := "none"
	if inst, ok := whatsapp.DeviceFromContext(ctx); ok {
		id = inst.ID()
	}
	s.devices = append(s.devices, id)
}

func (s *sentFrom) SendText(ctx context.Context, _ domainSend.MessageRequest) (domainSend.GenericResponse, error) {
	s.note(ctx)
	return domainSend.GenericResponse{MessageID: "M1"}, nil
}

type lookedUp struct {
	domainUser.IUserUsecase
	*sentFrom
}

func (l lookedUp) IsOnWhatsApp(ctx context.Context, _ domainUser.CheckRequest) (domainUser.CheckResponse, error) {
	l.note(ctx)
	return domainUser.CheckResponse{IsOnWhatsApp: true}, nil
}

type numberKeyApp struct {
	t     *testing.T
	app   *fiber.App
	rt    *multiuser.Runtime
	dm    *whatsapp.DeviceManager
	user  *store.User
	key   string // covers d_alice only
	full  string // the same person's ordinary key
	admin *http.Cookie
	sent  *sentFrom
}

// newNumberKeyApp is the whole app with an ADMIN who owns two numbers (d_alice
// and d_bob) and holds a key for the first one.
func newNumberKeyApp(t *testing.T) *numberKeyApp {
	t.Helper()
	x := &numberKeyApp{t: t, sent: &sentFrom{}}
	savedSend, savedUser := sendUsecase, userUsecase
	sendUsecase, userUsecase = x.sent, lookedUp{sentFrom: x.sent}
	t.Cleanup(func() { sendUsecase, userUsecase = savedSend, savedUser })
	x.app, x.rt, x.dm = newMultiUserAppWith(t, uimcp.Deps{}, func(s *multiuser.Settings) {
		s.Superadmins = map[string]bool{"+27825550100": true}
	})
	ctx := context.Background()
	var err error
	x.user, err = x.rt.Store.CreateUser(ctx, "+27825550100")
	require.NoError(t, err)
	require.NoError(t, x.rt.Store.SetOwner(ctx, "d_alice", x.user.ID))
	require.NoError(t, x.rt.Store.SetOwner(ctx, "d_bob", x.user.ID))
	require.NoError(t, x.rt.Store.RecordIdentity(ctx, "d_alice", "27825550100", ""))
	require.NoError(t, x.rt.Store.RecordIdentity(ctx, "d_bob", "27825550102", ""))
	x.key, _, err = x.rt.Store.CreateNumberAPIKey(ctx, x.user.ID, "JoynUs", "d_alice")
	require.NoError(t, err)
	x.full, _, err = x.rt.Store.CreateAPIKey(ctx, x.user.ID, "ordinary")
	require.NoError(t, err)
	raw, err := x.rt.Store.CreateSession(ctx, x.user.ID, "", time.Hour)
	require.NoError(t, err)
	x.admin = &http.Cookie{Name: x.rt.Auth.CookieName(), Value: raw}
	return x
}

func (x *numberKeyApp) do(key, method, path, ctype, body string, headers ...string) (int, map[string]any) {
	x.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	resp, err := x.app.Test(req, fiber.TestConfig{Timeout: 0})
	require.NoError(x.t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

const jsonType, formType = "application/json", "application/x-www-form-urlencoded"

// What the key may do. This list is written out by hand on purpose: it is the
// answer to compare the gate with, not a copy of the gate's own table.
var numberKeyMay = map[string]bool{
	"GET /devices": true, "GET /devices/:device_id": true, "GET /devices/:device_id/status": true,
	"GET /user/check": true, "DELETE /api-keys/current": true,
	"POST /send/message": true, "POST /send/image": true, "POST /send/file": true, "POST /send/video": true,
	"POST /send/sticker": true, "POST /send/contact": true, "POST /send/link": true, "POST /send/location": true,
	"POST /send/audio": true, "POST /send/poll": true,
}

// Every route the app really has, whatever adds it: a one-number key is
// refused on all of them but the few above. A route added tomorrow is walked
// here without anyone touching this test, and is refused until it is allowed.
func TestOneNumberKeyIsRefusedOnEveryOtherRoute(t *testing.T) {
	x := newNumberKeyApp(t)
	x.app.Get("/added/tomorrow", func(c fiber.Ctx) error { return c.SendString("in") })
	seen, refused := map[string]bool{}, 0
	for _, r := range x.app.GetRoutes(true) {
		for _, own := range []string{"d_alice", "d_bob"} {
			path := r.Path
			for _, p := range r.Params {
				path = strings.ReplaceAll(path, ":"+p, own)
			}
			path = strings.NewReplacer("*", "x", "+", "x", "?", "").Replace(path)
			name := r.Method + " " + r.Path
			if numberKeyMay[name] {
				seen[name] = true
				continue
			}
			if r.Method == http.MethodConnect || r.Method == http.MethodTrace {
				continue // no route of ours; the test client cannot send them
			}
			status, body := x.do(x.key, r.Method, path, "", "")
			require.Equal(t, http.StatusForbidden, status, "%s as %s", name, path)
			if r.Method != http.MethodHead {
				require.Equal(t, "KEY_SCOPE_REFUSED", body["code"], name)
			}
			refused++
		}
	}
	require.Len(t, seen, len(numberKeyMay), "every allowed route exists")
	require.Greater(t, refused, 200, "the walk really covered the app")
	require.Empty(t, x.sent.devices)

	// Paths and spellings no route list shows.
	for _, r := range [][2]string{
		{"GET", "/"}, {"GET", "/account"}, {"GET", "/admin/users"}, {"GET", "/admin/settings"}, {"POST", "/mcp"}, {"GET", "/mcp"},
		{"GET", "/nothing/here"}, {"HEAD", "/devices"}, {"OPTIONS", "/devices"}, {"GET", "/devices/"}, {"GET", "/Devices"},
		{"POST", "/send/message/"}, {"POST", "/SEND/message"}, {"POST", "//send/message"}, {"POST", "/send/%6dessage"},
		{"GET", "/devices/d_alice/status/"}, {"GET", "/devices/d_alice/webhook"}, {"PUT", "/devices/d_alice/send-only"},
		{"DELETE", "/devices/d_alice"}, {"POST", "/devices/d_alice/logout"}, {"GET", "/app/status"}, {"GET", "/app/devices"},
		{"POST", "/send/presence"}, {"POST", "/send/chat-presence"}, {"GET", "/ws"}, {"GET", "/files/d_alice/x"},
	} {
		status, _ := x.do(x.key, r[0], r[1], "", "")
		require.Equal(t, http.StatusForbidden, status, r)
		// A good session cookie riding along adds nothing.
		status, _ = x.do(x.key, r[0], r[1], "", "", "Cookie", x.admin.String())
		require.Equal(t, http.StatusForbidden, status, r)
	}
	// The same person's ordinary key is not in the way of any of this.
	status, _ := x.do(x.full, "GET", "/added/tomorrow", "", "", "X-Device-Id", "d_alice")
	require.Equal(t, http.StatusOK, status)
	status, _ = x.do(x.full, "GET", "/app/devices", "", "")
	require.NotEqual(t, http.StatusForbidden, status)
}

func TestOneNumberKeyMaySendLookUpAndReadItsOwnNumber(t *testing.T) {
	x := newNumberKeyApp(t)
	status, body := x.do(x.key, "GET", "/devices", "", "")
	require.Equal(t, http.StatusOK, status)
	list := body["results"].([]any)
	require.Len(t, list, 1, "only its own")
	require.Equal(t, "d_alice", list[0].(map[string]any)["id"])

	status, body = x.do(x.key, "GET", "/devices/d_alice", "", "")
	require.Equal(t, http.StatusOK, status, body)
	status, body = x.do(x.key, "GET", "/devices/d_alice/status", "", "")
	require.Equal(t, http.StatusOK, status, body)

	// The person has two numbers, so an ordinary key has to say which. This
	// one never does, and never uses the other.
	status, _ = x.do(x.full, "POST", "/send/message", jsonType, `{"phone":"1","message":"hi"}`)
	require.Equal(t, http.StatusBadRequest, status)
	for _, named := range [][]string{nil, {"X-Device-Id", "d_alice"}, {"X-Device-Id", ""}} {
		status, body = x.do(x.key, "POST", "/send/message", jsonType, `{"phone":"1","message":"hi"}`, named...)
		require.Equal(t, http.StatusOK, status, body)
	}
	status, _ = x.do(x.key, "POST", "/send/message?device_id=d_alice", formType, "phone=1&message=hi&device_id=d_alice")
	require.Equal(t, http.StatusOK, status)
	status, _ = x.do(x.key, "GET", "/user/check?phone=27825550199", "", "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []string{"d_alice", "d_alice", "d_alice", "d_alice", "d_alice"}, x.sent.devices)
}

func TestOneNumberKeyCannotNameAnotherNumber(t *testing.T) {
	x := newNumberKeyApp(t)
	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	require.NoError(t, w.WriteField("phone", "1"))
	require.NoError(t, w.WriteField("device_id", "d_bob"))
	require.NoError(t, w.Close())
	msg := `{"phone":"1","message":"hi"`
	for _, r := range []struct {
		method, path, ctype, body string
		headers                   []string
	}{
		{"GET", "/devices/d_bob", "", "", nil},
		{"GET", "/devices/d_bob/status", "", "", nil},
		{"GET", "/devices/d_none/status", "", "", nil},
		{"GET", "/devices/D_ALICE", "", "", nil},
		{"GET", "/devices?device_id=d_bob", "", "", nil},
		{"GET", "/user/check?phone=1&device_id=d_bob", "", "", nil},
		{"POST", "/send/message", jsonType, msg + "}", []string{"X-Device-Id", "d_bob"}},
		{"POST", "/send/message", jsonType, msg + "}", []string{"X-Device-Id", "d%5Fbob"}},
		{"POST", "/send/message", jsonType, msg + "}", []string{"X-Device-Id", "d_alice", "X-Device-Id", "d_bob"}},
		{"POST", "/send/message?device_id=d_alice&device_id=d_bob", jsonType, msg + "}", nil},
		{"POST", "/send/message?Device_ID=d_bob", jsonType, msg + "}", []string{"X-Device-Id", "d_alice"}},
		{"POST", "/send/message", jsonType, msg + `,"device_id":"d_bob"}`, nil},
		{"POST", "/send/message", jsonType, msg + `,"device_id":"d_bob","device_id":"d_alice"}`, nil},
		{"POST", "/send/message", jsonType, msg + `,"\u0064evice_id":"d_bob"}`, nil},
		{"POST", "/send/message", jsonType, msg + `,"more":[{"DeviceID":"d_bob"}]}`, nil},
		{"POST", "/send/message", jsonType, msg + `,"device_id":["d_bob"]}`, nil},
		{"POST", "/send/message", formType, "phone=1&message=hi&device_id=d_bob", nil},
		{"POST", "/send/message", formType, "phone=1&message=hi&a%5Bdevice_id%5D=d_bob", nil},
		{"POST", "/send/message", w.FormDataContentType(), form.String(), nil},
	} {
		status, body := x.do(x.key, r.method, r.path, r.ctype, r.body, r.headers...)
		require.Equal(t, http.StatusNotFound, status, "%s %s %s %v", r.method, r.path, r.body, r.headers)
		require.Equal(t, "NOT_FOUND", body["code"])
	}
	// A body it cannot read whole could name one, so it is refused.
	for _, r := range [][3]string{
		{"application/xml", "<a><device_id>d_bob</device_id></a>"}, {"application/x+json", msg + "}"}, {"", msg + "}"},
		{jsonType, msg}, {jsonType, msg + `}{"device_id":"d_bob"}`}, {jsonType, msg + "}", "gzip"},
	} {
		status, _ := x.do(x.key, "POST", "/send/message", r[0], r[1], "Content-Encoding", r[2])
		require.Equal(t, http.StatusBadRequest, status, r)
	}
	require.Empty(t, x.sent.devices)
}

// A scheduled send runs later as the number itself, after the key may have
// been revoked, so this key cannot leave one behind.
func TestOneNumberKeyCannotScheduleASend(t *testing.T) {
	x := newNumberKeyApp(t)
	for _, r := range [][2]string{
		{jsonType, `{"phone":"1","message":"hi","scheduled_at":"2030-01-01T10:00:00Z"}`},
		{jsonType, `{"phone":"1","message":"hi","Scheduled_At":"2030-01-01T10:00:00Z"}`},
		{jsonType, `{"phone":"1","message":"hi","ſcheduled_at":"2030-01-01T10:00:00Z"}`},
		{formType, url.Values{"phone": {"1"}, "message": {"hi"}, "scheduled_at": {"2030-01-01T10:00:00Z"}}.Encode()},
	} {
		status, body := x.do(x.key, "POST", "/send/message", r[0], r[1])
		require.Equal(t, http.StatusForbidden, status, r)
		require.Equal(t, "KEY_SCOPE_REFUSED", body["code"])
	}
	require.Empty(t, x.sent.devices)
	status, _ := x.do(x.key, "POST", "/send/message", jsonType, `{"phone":"1","message":"hi","scheduled_at":""}`)
	require.Equal(t, http.StatusOK, status, "an empty one is no schedule")
}

func TestOneNumberKeyDiesWhenItsNumberGoesOrChanges(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(*numberKeyApp){
		"removed": func(x *numberKeyApp) { require.NoError(t, x.rt.Store.RemoveOwner(ctx, "d_alice")) },
		"relinked": func(x *numberKeyApp) {
			require.NoError(t, x.rt.Store.RecordIdentity(ctx, "d_alice", "27825550999", ""))
		},
		"disabled": func(x *numberKeyApp) {
			require.NoError(t, x.rt.Store.SetUserStatus(ctx, x.user.ID, store.StatusDisabled))
		},
	} {
		x := newNumberKeyApp(t)
		status, _ := x.do(x.key, "GET", "/devices", "", "")
		require.Equal(t, http.StatusOK, status)
		end(x)
		for _, path := range []string{"/devices", "/user/check?phone=1"} {
			status, _ = x.do(x.key, "GET", path, "", "")
			require.Equal(t, http.StatusUnauthorized, status, name)
		}
		status, _ = x.do(x.key, "POST", "/devices/d_alice/logout", "", "")
		require.Equal(t, http.StatusUnauthorized, status, "%s: a dead key learns nothing about what it could do", name)
	}
}

func TestAKeyRevokesItself(t *testing.T) {
	x := newNumberKeyApp(t)
	provisioning, _, err := x.rt.Store.CreateProvisioningAPIKey(context.Background(), x.user.ID, "ChattER")
	require.NoError(t, err)
	for i, key := range []string{x.key, x.full, provisioning} {
		status, body := x.do(key, "DELETE", "/api-keys/current", "", "")
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, "SUCCESS", body["code"])
		status, _ = x.do(key, "DELETE", "/api-keys/current", "", "")
		require.Equal(t, http.StatusUnauthorized, status, "gone at once")
		left, err := x.rt.Store.APIKeysOf(context.Background(), x.user.ID)
		require.NoError(t, err)
		require.Len(t, left, 2-i, "only itself")
	}
}

func TestACookieSessionHasNoKeyToRevoke(t *testing.T) {
	x := newNumberKeyApp(t)
	status, body := x.do("", "DELETE", "/api-keys/current", "", "", "Cookie", x.admin.String())
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "NO_API_KEY", body["code"])
	status, _ = x.do("", "DELETE", "/api-keys/current", "", "")
	require.Equal(t, http.StatusUnauthorized, status)
	left, err := x.rt.Store.APIKeysOf(context.Background(), x.user.ID)
	require.NoError(t, err)
	require.Len(t, left, 2)
}

// The slot holds another number already, though nothing has recorded it yet.
func TestOneNumberKeyIsRevokedWhenTheLiveNumberDiffers(t *testing.T) {
	x := newNumberKeyApp(t)
	link := func(phone string) {
		jid := types.NewJID(phone, types.DefaultUserServer)
		inst, ok := x.dm.GetDevice("d_alice")
		require.True(t, ok)
		inst.SetClient(whatsmeow.NewClient(&wmstore.Device{ID: &jid}, nil))
	}
	link("27825550100")
	status, _ := x.do(x.key, "GET", "/devices", "", "")
	require.Equal(t, http.StatusOK, status)
	link("27825550999")
	status, _ = x.do(x.key, "GET", "/devices", "", "")
	require.Equal(t, http.StatusUnauthorized, status)
	left, err := x.rt.Store.APIKeysOf(context.Background(), x.user.ID)
	require.NoError(t, err)
	require.Len(t, left, 1, "revoked for good")
}
