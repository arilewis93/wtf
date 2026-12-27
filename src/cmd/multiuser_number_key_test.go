package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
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
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	uimcp "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// sentFrom records which number each send and lookup really used.
type sentFrom struct {
	domainSend.ISendUsecase
	devices []string
	to      []string // the recipient each send read
	quiet   bool     // the last send was told to mention nobody
	fail    error    // what the next sends answer
}

func (s *sentFrom) note(ctx context.Context) {
	id := "none"
	if inst, ok := whatsapp.DeviceFromContext(ctx); ok {
		id = inst.ID()
	}
	s.devices = append(s.devices, id)
}

func (s *sentFrom) SendText(ctx context.Context, r domainSend.MessageRequest) (domainSend.GenericResponse, error) {
	s.note(ctx)
	s.to, s.quiet = append(s.to, r.Phone), domainSend.MentionsOff(ctx)
	if s.fail != nil {
		return domainSend.GenericResponse{}, s.fail
	}
	return domainSend.GenericResponse{MessageID: "M1"}, nil
}

func (s *sentFrom) SendImage(ctx context.Context, r domainSend.ImageRequest) (domainSend.GenericResponse, error) {
	return s.SendText(ctx, domainSend.MessageRequest{BaseRequest: r.BaseRequest})
}

func (s *sentFrom) SendLink(ctx context.Context, r domainSend.LinkRequest) (domainSend.GenericResponse, error) {
	return s.SendText(ctx, domainSend.MessageRequest{BaseRequest: r.BaseRequest})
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
	"POST /send/message": true, "POST /send/image": true, "POST /send/link": true,
}

// What answers anybody, before a key is looked at: a health check, and uploads
// that go by a one-time ticket in the path. By hand, for the same reason.
var numberKeyPublic = map[string]bool{
	"GET /health": true, "PUT /uploads/:id": true, "GET /uploads/:id/*": true,
}

// Every route the app really has, whatever adds it: a one-number key is
// refused on all of them but the few above. A route added tomorrow is walked
// here without anyone touching this test, and is refused until it is allowed.
func TestOneNumberKeyIsRefusedOnEveryOtherRoute(t *testing.T) {
	x := newNumberKeyApp(t)
	x.app.Get("/added/tomorrow", func(c fiber.Ctx) error { return c.SendString("in") })
	public := map[string]bool{}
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
			if numberKeyPublic[name] {
				public[name] = true
				without, _ := x.do("", r.Method, path, "", "")
				require.Equal(t, without, status, "%s: the key adds nothing", name)
				continue
			}
			require.Equal(t, http.StatusForbidden, status, "%s as %s", name, path)
			if r.Method != http.MethodHead {
				require.Equal(t, "KEY_SCOPE_REFUSED", body["code"], name)
			}
			refused++
		}
	}
	require.Len(t, seen, len(numberKeyMay), "every allowed route exists")
	require.Len(t, public, len(numberKeyPublic), "every public route exists")
	require.Greater(t, refused, 200, "the walk really covered the app")
	require.Empty(t, x.sent.devices)

	// Paths and spellings no route list shows.
	for _, r := range [][2]string{
		{"GET", "/"}, {"GET", "/account"}, {"GET", "/admin/users"}, {"GET", "/admin/settings"}, {"POST", "/mcp"}, {"GET", "/mcp"},
		{"GET", "/nothing/here"}, {"HEAD", "/devices"}, {"OPTIONS", "/devices"}, {"GET", "/devices/"}, {"GET", "/Devices"},
		{"POST", "/send/message/"}, {"POST", "/SEND/message"}, {"POST", "//send/message"}, {"POST", "/send/%6dessage"},
		{"GET", "/devices/d_alice/status/"}, {"GET", "/devices/d_alice/webhook"}, {"PUT", "/devices/d_alice/send-only"},
		{"DELETE", "/devices/d_alice"}, {"POST", "/devices/d_alice/logout"}, {"GET", "/app/status"}, {"GET", "/app/devices"},
		{"POST", "/send/file"}, {"POST", "/send/video"}, {"POST", "/send/audio"}, {"POST", "/send/sticker"},
		{"POST", "/send/contact"}, {"POST", "/send/location"}, {"POST", "/send/poll"}, {"POST", "/send/presence"}, {"POST", "/send/chat-presence"}, {"GET", "/ws"}, {"GET", "/files/d_alice/x"},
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

// It sends to people, by number, and says only what it was given: no group,
// status, channel or private id, nobody mentioned, and nothing quoted from what
// is stored for the number.
func TestOneNumberKeySendsOnlyToAPhoneNumber(t *testing.T) {
	x := newNumberKeyApp(t)
	send := func(path, ctype, body string) (int, map[string]any) { return x.do(x.key, "POST", path, ctype, body) }
	multi := func(fields ...string) (string, string) {
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		for i := 0; i+1 < len(fields); i += 2 {
			require.NoError(t, w.WriteField(fields[i], fields[i+1]))
		}
		require.NoError(t, w.Close())
		return w.FormDataContentType(), b.String()
	}
	for _, to := range []string{"12036304000000@g.us", "1234567890123456", "123456789012345678", "status@broadcast",
		"120363040000000000@newsletter", "9876543210@lid", "27825550199:3@s.whatsapp.net", "27825550199@s.whatsapp.net@g.us",
		"27825550199@c.us", "0@s.whatsapp.net@lid", "@s.whatsapp.net", "27825550199-1500000000", "+27825550199", " 27825550199", "\u0662\u0667", "27825550199@S.WHATSAPP.NET"} {
		quoted := strings.ReplaceAll(to, "\\", "")
		for _, path := range []string{"/send/message", "/send/image", "/send/link"} {
			status, body := send(path, jsonType, `{"phone":"`+to+`","message":"hi"}`)
			require.Equal(t, http.StatusForbidden, status, "%s to %s", path, to)
			require.Equal(t, "KEY_SCOPE_REFUSED", body["code"])
			status, _ = send(path, formType, url.Values{"phone": {quoted}, "message": {"hi"}}.Encode())
			require.Equal(t, http.StatusForbidden, status, "%s to %s", path, to)
		}
	}
	ctype, body := multi("phone", "27825550199", "phone", "123456@g.us", "message", "hi")
	status, _ := send("/send/message", ctype, body)
	require.Equal(t, http.StatusForbidden, status, "the second of two")
	for _, extra := range []string{`"phone":"1@g.us"`, `"Phone":"1@g.us"`, `"PHONE":"1@g.us"`, `"\u0070hone":"1@g.us"`, `"phone":["1@g.us"]`,
		`"BaseRequest":{"phone":"1@g.us"}`, `"reply_message_id":"3EB0"`, `"Reply_Message_ID":"3EB0"`, `"reply_message_id":7`,
		`"mentions":["27825550111"]`, `"mentions":["@everyone"]`, `"MENTIONS":["27825550111"]`, `"allow_reshare":true`, `"added_tomorrow":"x"`} {
		for _, b := range []string{`{"phone":"27825550199","message":"hi",` + extra + `}`, `{` + extra + `,"phone":"27825550199","message":"hi"}`} {
			status, body := send("/send/message", jsonType, b)
			require.Equal(t, http.StatusForbidden, status, b)
			require.Equal(t, "KEY_SCOPE_REFUSED", body["code"])
		}
	}
	for _, f := range []string{"phone=1%40g.us", "BaseRequest.phone=1%40g.us", "Phone=1%40g.us", "reply_message_id=3EB0", "reply_message_id%5B%5D=3EB0",
		"mentions=27825550111", "mentions%5B0%5D=27825550111", "mentions%5B%5D=27825550111"} {
		status, _ := send("/send/message", formType, "phone=27825550199&message=hi&"+f)
		require.Equal(t, http.StatusForbidden, status, f)
	}
	require.Empty(t, x.sent.to)

	// What it is for still works, and fields sent empty say nothing.
	for _, r := range [][3]string{
		{"/send/message", jsonType, `{"phone":"27825550199","message":"hi","link_preview":true,"duration":86400,"is_forwarded":false,"reply_message_id":"","mentions":[],"scheduled_at":null}`},
		{"/send/message", formType, "phone=27825550199%40s.whatsapp.net&message=hi&link_preview=true"},
		{"/send/image", jsonType, `{"phone":"27825550199","caption":"hi","image_url":"https://example.com/a.png","view_once":false,"compress":true,"hd":false}`},
		{"/send/link", jsonType, `{"phone":"27825550199","caption":"hi","link":"https://example.com"}`},
	} {
		status, body := send(r[0], r[1], r[2])
		require.Equal(t, http.StatusOK, status, body)
		require.True(t, x.sent.quiet, "an @number in the text mentions nobody")
	}
	require.Equal(t, []string{"27825550199@s.whatsapp.net", "27825550199@s.whatsapp.net", "27825550199@s.whatsapp.net", "27825550199@s.whatsapp.net"}, x.sent.to)
	status, _ = x.do(x.full, "POST", "/send/message", jsonType, `{"phone":"123456789@g.us","message":"hi","reply_message_id":"3EB0"}`, "X-Device-Id", "d_alice")
	require.Equal(t, http.StatusOK, status)
	require.False(t, x.sent.quiet, "an ordinary key is not touched")
}

// A picture arrives as a file, under the one name the image route reads.
func TestOneNumberKeySendsAPictureFile(t *testing.T) {
	x := newNumberKeyApp(t)
	for name, want := range map[string]int{"image": http.StatusOK, "phone": http.StatusForbidden, "video": http.StatusForbidden} {
		var b bytes.Buffer
		w := multipart.NewWriter(&b)
		require.NoError(t, w.WriteField("phone", "27825550199"))
		f, err := w.CreateFormFile(name, "a.png")
		require.NoError(t, err)
		_, _ = f.Write(bytes.Repeat([]byte("x"), 2<<20))
		require.NoError(t, w.Close())
		status, body := x.do(x.key, "POST", "/send/image", w.FormDataContentType(), b.String())
		require.Equal(t, want, status, "%s %v", name, body)
	}
}

// Errors name files on this server and addresses inside its network.
func TestOneNumberKeyIsNotToldWhatFailedInside(t *testing.T) {
	x := newNumberKeyApp(t)
	const secret = `open statics/senditems/x.png: dial tcp 10.0.0.7:80: refused`
	for _, r := range []struct {
		err    error
		status int
		code   string
		keeps  bool
	}{
		{pkgError.InternalServerError(secret), 500, "INTERNAL_SERVER_ERROR", false},
		{errors.New(secret), 500, "INTERNAL_SERVER_ERROR", false},
		{pkgError.WaUploadMediaError(secret), 500, "UPLOAD_MEDIA_ERROR", false},
		{fmt.Errorf("sending: %w", errors.New(secret)), 500, "INTERNAL_SERVER_ERROR", false},
		{pkgError.ErrLookupFailed, 502, "LOOKUP_FAILED", true},
		{pkgError.ValidationError("message: cannot be blank."), 400, "VALIDATION_ERROR", true},
		{pkgError.InvalidJID("Phone 1 is not on whatsapp"), 400, "INVALID_JID", true},
		{pkgError.ErrNotLoggedIn, 401, "AUTHENTICATION_ERROR", true},
		{context.DeadlineExceeded, 504, "GATEWAY_TIMEOUT", true},
	} {
		x.sent.fail = r.err
		for _, key := range []string{x.key, x.full} {
			status, body := x.do(key, "POST", "/send/message", jsonType, `{"phone":"27825550199","message":"hi"}`, "X-Device-Id", "d_alice")
			require.Equal(t, r.status, status, "%v", r.err)
			require.Equal(t, r.code, body["code"])
			if key == x.key {
				require.NotContains(t, body["message"], "10.0.0.7")
				require.NotContains(t, body["message"], "senditems")
				require.NotEmpty(t, body["message"])
			}
			if key == x.full || r.keeps {
				if r.code != "GATEWAY_TIMEOUT" {
					require.Equal(t, r.err.Error(), body["message"])
				}
			}
		}
	}
}

// A refusal always says which one it is, in JSON, for every kind of caller.
func TestEveryRefusalOnTheKeysRoutesCarriesACode(t *testing.T) {
	x := newNumberKeyApp(t)
	routes := [][2]string{{"GET", "/devices"}, {"GET", "/devices/d_alice"}, {"GET", "/devices/d_alice/status"}, {"GET", "/user/check?phone=1"},
		{"POST", "/send/message"}, {"POST", "/send/image"}, {"POST", "/send/link"}, {"DELETE", "/api-keys/current"}}
	check := func(status int, code, key, method, path string, headers ...string) {
		t.Helper()
		if !strings.Contains(strings.Join(headers, " "), "Accept") {
			headers = append(headers, "Accept", "*/*") // as curl and most programs send
		}
		got, body := x.do(key, method, path, "", "", headers...)
		require.Equal(t, status, got, "%s %s: %v", method, path, body)
		require.Equal(t, code, body["code"], "%s %s", method, path)
		require.NotEmpty(t, body["message"])
	}
	for _, r := range routes {
		check(401, "UNAUTHENTICATED", "", r[0], r[1])
		check(401, "UNAUTHENTICATED", "", r[0], r[1], "Accept", "text/html")
		check(401, "INVALID_API_KEY", "wtfk_wrong", r[0], r[1])
		check(401, "UNAUTHENTICATED", "", r[0], r[1], "Authorization", "Bearer nonsense") // no key of ours at all
		path, _, _ := strings.Cut(r[1], "?")
		check(403, "KEY_SCOPE_REFUSED", x.key, "PATCH", path)
		check(403, "KEY_SCOPE_REFUSED", x.key, r[0], path+"/nothing/here")
		check(405, "METHOD_NOT_ALLOWED", x.full, "PATCH", path, "X-Device-Id", "d_alice")
		if !strings.HasPrefix(path, "/devices/") {
			check(404, "NOT_FOUND", x.full, r[0], path+"/nothing/here", "X-Device-Id", "d_alice")
		}
	}
	for _, key := range []string{x.key, x.full} {
		check(404, "NOT_FOUND", key, "GET", "/devices/d_none")
		check(404, "NOT_FOUND", key, "GET", "/devices/d_none/status")
	}
	check(404, "NOT_FOUND", x.key, "POST", "/send/message", "X-Device-Id", "d_none")
	check(404, "DEVICE_NOT_FOUND", x.full, "POST", "/send/message", "X-Device-Id", "d_none")
	check(401, "UNAUTHENTICATED", "", "GET", "/api-keys/current")
	check(405, "METHOD_NOT_ALLOWED", x.full, "GET", "/api-keys/current", "X-Device-Id", "d_alice")
	// A program that names a path wrong still gets no web page.
	check(404, "NOT_FOUND", x.full, "GET", "/device/d_alice", "X-Device-Id", "d_alice")
}

// A body that is missing or was cut off on the way is told apart from everything
// else a send can go wrong with, and in JSON.
func TestABodyThatIsEmptyOrCutOffIsABadRequest(t *testing.T) {
	x := newNumberKeyApp(t)
	const multi = "multipart/form-data; boundary=XX"
	whole := "--XX\r\nContent-Disposition: form-data; name=\"phone\"\r\n\r\n27821234567\r\n" +
		"--XX\r\nContent-Disposition: form-data; name=\"image\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\nPNGDATA\r\n--XX--\r\n"
	bad := [][2]string{{"", ""}, {jsonType, ""}, {formType, ""}, {multi, ""}, {jsonType, `{"phone":"2782`}, {"multipart/form-data", whole},
		{jsonType, "  "}}
	// A form is read before any route: only a real connection shows what a
	// client then gets.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = x.app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = x.app.Shutdown() })
	overTheWire := func(path, body string) (int, map[string]any, string) {
		req, err := http.NewRequest("POST", "http://"+ln.Addr().String()+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+x.key)
		req.Header.Set("Content-Type", multi)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, string(raw)
	}
	// Cut off between two fields it reads as a shorter form, and the send then
	// asks for what is missing.
	for _, path := range []string{"/send/message", "/send/image"} {
		for _, cut := range []int{1, 4, 60, 170, len(whole) - 17, len(whole) - 8} {
			status, body, raw := overTheWire(path, whole[:cut])
			assert.Equal(t, 400, status, "%s %d: %s", path, cut, raw)
			assert.Equal(t, "BAD_REQUEST", body["code"], "%s %d: %s", path, cut, raw)
			assert.Equal(t, "send the body as valid JSON or as a form", body["message"], "%s %d", path, cut)
		}
	}
	require.Empty(t, x.sent.devices)
	status, _, raw := overTheWire("/send/image", whole)
	require.Equal(t, 200, status, raw)
	x.sent.devices = nil
	for _, path := range []string{"/send/message", "/send/image", "/send/link"} {
		for _, b := range bad {
			status, body := x.do(x.key, "POST", path, b[0], b[1])
			assert.Equal(t, 400, status, "%s %q: %v", path, b, body)
			assert.Equal(t, "BAD_REQUEST", body["code"], "%s %q", path, b)
			require.NotEmpty(t, body["message"])
		}
	}
	require.Empty(t, x.sent.devices)
	status, body := x.do(x.key, "POST", "/send/image", multi, whole)
	require.Equal(t, 200, status, body)
	// The rest have no body to send.
	for _, path := range []string{"/devices", "/devices/d_alice", "/devices/d_alice/status", "/user/check?phone=1"} {
		status, body := x.do(x.key, "GET", path, "", "")
		require.Equal(t, 200, status, "%s: %v", path, body)
	}
	status, body = x.do(x.key, "DELETE", "/api-keys/current", "", "")
	require.Equal(t, 200, status, body)
}

// While the saved numbers are not loaded, one that is missing is not gone: a
// client told 404 would throw its link away.
func TestANumberThatIsNotLoadedYetIsNotReportedAsGone(t *testing.T) {
	for _, one := range []bool{true, false} {
		x := newNumberKeyApp(t)
		x.dm.RemoveDevice("d_alice")
		key, more := x.key, []string(nil)
		if !one {
			key, more = x.full, []string{"X-Device-Id", "d_alice"}
		}
		status, body := x.do(key, "GET", "/devices/d_alice", "", "")
		require.Equal(t, 404, status, body)
		require.Equal(t, "NOT_FOUND", body["code"])

		// The WhatsApp store cannot be read.
		require.Error(t, x.dm.LoadExistingDevices(context.Background()))
		require.True(t, x.dm.NotReady())
		for _, r := range [][4]string{{"GET", "/devices"}, {"GET", "/devices/d_alice"}, {"GET", "/devices/d_alice/status"},
			{"GET", "/user/check?phone=1"}, {"POST", "/send/message", jsonType, `{"phone":"1","message":"hi"}`}} {
			status, body := x.do(key, r[0], r[1], r[2], r[3], more...)
			require.Equal(t, 503, status, "%v %v", r, body)
			require.Equal(t, "DEVICES_LOADING", body["code"], r)
		}
		status, _ = x.do("", "GET", "/health", "", "")
		require.Equal(t, 503, status)
		// Somebody else's, or nobody's, stays a plain 404.
		status, _ = x.do(key, "GET", "/devices/d_none", "", "")
		require.Equal(t, 404, status)
		require.Empty(t, x.sent.devices)
	}
}

// The status says whether the link may be used, so a client need not guess how
// long a refusal takes.
func TestTheStatusSaysWhetherTheLinkWasAccepted(t *testing.T) {
	x := newNumberKeyApp(t)
	ctx := context.Background()
	status := func() map[string]any {
		_, one := x.do(x.key, "GET", "/devices/d_alice", "", "")
		_, short := x.do(x.key, "GET", "/devices/d_alice/status", "", "")
		a, b := one["results"].(map[string]any), short["results"].(map[string]any)
		require.Equal(t, a["link"], b["link"])
		require.Equal(t, a["link_refusal"], b["link_refusal"])
		require.Equal(t, a["link_refused_at"], b["link_refused_at"])
		return b
	}
	require.Equal(t, "unlinked", status()["link"])
	jid := types.NewADJID("27825550100", 0, 7)
	inst, _ := x.dm.GetDevice("d_alice")
	inst.SetClient(whatsmeow.NewClient(&wmstore.Device{ID: &jid}, nil))
	require.Equal(t, "checking", status()["link"])
	require.NoError(t, x.rt.Store.AcceptLink(ctx, "d_alice", jid.String()))
	require.Equal(t, "linked", status()["link"])
	require.NotContains(t, status(), "link_refusal")
	inst.ResetClient()
	require.Equal(t, "unlinked", status()["link"])
	require.NoError(t, x.rt.Store.RecordRefusal(ctx, "d_alice", store.RefusalDuplicate))
	require.Equal(t, "refused", status()["link"])
	require.Equal(t, "duplicate", status()["link_refusal"])
	require.NotEmpty(t, status()["link_refused_at"])
}
