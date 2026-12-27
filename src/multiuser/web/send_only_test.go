package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/owners"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

const askToDelete = "Send only deletes the messages, chats and media stored here for this number."

// sendOnlyEnv is the signed-in admin with a linked number and an unfinished
// slot, and another person's number.
func sendOnlyEnv(t *testing.T) (*env, *devStub, *http.Cookie, string) {
	t.Helper()
	stub := &devStub{stored: map[string]bool{"d_work": true}, devices: []domainDevice.Device{
		{ID: "d_work", DisplayName: "Work", PhoneNumber: "15555550142", State: domainDevice.DeviceStateLoggedIn},
		{ID: "d_slot"}, {ID: "d_theirs", PhoneNumber: "15555550190", State: domainDevice.DeviceStateLoggedIn}}}
	e := newEnv(t)
	e.d.Devices = owners.NewScopedDevices(stub, e.st)
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler(e.d)})
	app.Use(e.d.Auth.Middleware())
	Mount(app, e.d)
	e.app = app
	ck, me := signedIn(t, e, "+27825550100")
	_, other := signedIn(t, e, "+27825550102")
	for id, owner := range map[string]string{"d_work": me, "d_slot": me, "d_theirs": other} {
		require.NoError(t, e.st.SetOwner(context.Background(), id, owner))
	}
	return e, stub, ck, csrfFor(t, e, ck)
}

func (s *devStub) sendOnly(id string) bool {
	for _, d := range s.devices {
		if d.ID == id {
			return d.SendOnly
		}
	}
	return false
}

func submitForm(t *testing.T, e *env, ck *http.Cookie, csrf, path string, form url.Values) (*http.Response, string) {
	t.Helper()
	form.Set("csrf", csrf)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(ck)
	return e.do(t, req)
}

// The choice is beside the QR code, the phone number form and the pairing
// code, and saves the moment it is ticked.
func TestLinkDialogOffersSendOnly(t *testing.T) {
	e, stub, ck, csrf := sendOnlyEnv(t)
	const box = `hx-post="/ui/devices/d_slot/send-only"`
	require.Contains(t, get(t, e, ck, "/ui/devices/d_slot/link"), box)
	require.Contains(t, htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/pair-code", url.Values{"phone": {"+15555550142"}}), box)

	body := htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/send-only", url.Values{"send_only": {"1"}})
	require.True(t, stub.sendOnly("d_slot"))
	require.Contains(t, body, "checked")
	require.Contains(t, get(t, e, ck, "/ui/devices/d_slot/link"), "checked", "getting a new code keeps the choice")

	body = htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/send-only", url.Values{}) // unticked
	require.False(t, stub.sendOnly("d_slot"))
	require.NotContains(t, body, "checked")
}

// The list behind the dialog shows the mark at once; a number just reserved has
// no row there yet (app.js sends row only when there is one).
func TestTickingSendOnlyRedrawsTheRowBehind(t *testing.T) {
	e, _, ck, csrf := sendOnlyEnv(t)
	on := url.Values{"send_only": {"1"}, "row": {"1"}}
	body := htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/send-only", on)
	require.Contains(t, body, `id="row-d_slot" hx-swap-oob="true"`)
	require.Contains(t, body, `<span class="tag">Send only</span>`)
	require.NotContains(t, body, "/row?n=", "nothing is being reconnected, so the row does not poll")
	on.Del("row")
	require.NotContains(t, htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/send-only", on), `id="row-d_slot"`)
	// A linked number's row goes with its own confirm dialog, drawn by the page.
	require.NotContains(t, htmxPost(t, e, ck, csrf, "/ui/devices/d_work/send-only",
		url.Values{"send_only": {"1"}, "confirm_delete": {"1"}, "row": {"1"}}), `id="row-d_work"`)
}

func TestLinkDialogAsksBeforeDeleting(t *testing.T) {
	e, stub, ck, csrf := sendOnlyEnv(t)
	stub.stored["d_slot"] = true // linked before, signed out since
	body := htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/send-only", url.Values{"send_only": {"1"}})
	require.False(t, stub.sendOnly("d_slot"))
	require.Contains(t, body, askToDelete)
	require.NotContains(t, body, "checked", "the box shows what is saved")
	body = htmxPost(t, e, ck, csrf, "/ui/devices/d_slot/send-only", url.Values{"send_only": {"1"}, "confirm_delete": {"1"}})
	require.True(t, stub.sendOnly("d_slot"))
	require.NotContains(t, body, askToDelete)
}

func TestNumberMenuTurnsSendOnlyOnAndOff(t *testing.T) {
	e, stub, ck, csrf := sendOnlyEnv(t)
	home := get(t, e, ck, "/")
	require.NotContains(t, home, `<span class="tag">Send only</span>`)
	require.Contains(t, home, "Turn on send only")
	require.Contains(t, home, "Its messages, chats and media stored here are deleted")
	require.Contains(t, home, "Use as sign-in number")

	resp, _ := submitForm(t, e, ck, csrf, "/ui/devices/d_work/send-only", url.Values{"send_only": {"1"}, "confirm_delete": {"1"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.True(t, stub.sendOnly("d_work"))
	home = get(t, e, ck, "/")
	require.Contains(t, home, `<span class="tag">Send only</span>`)
	require.Contains(t, home, "Turn off send only")
	require.NotContains(t, home, "Use as sign-in number")

	resp, _ = submitForm(t, e, ck, csrf, "/ui/devices/d_work/send-only", url.Values{})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.False(t, stub.sendOnly("d_work"))
}

func TestSendOnlyPageIsOwnerScopedAndNeedsCSRF(t *testing.T) {
	e, stub, ck, csrf := sendOnlyEnv(t)
	on := url.Values{"send_only": {"1"}, "confirm_delete": {"1"}}
	resp, _ := submitForm(t, e, ck, csrf, "/ui/devices/d_theirs/send-only", on)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.False(t, stub.sendOnly("d_theirs"))
	resp, _ = submitForm(t, e, ck, "wrong", "/ui/devices/d_work/send-only", on)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.False(t, stub.sendOnly("d_work"))
}

// The sign-in number has to receive, so neither can become the other.
func TestSigninNumberAndSendOnlyExcludeEachOther(t *testing.T) {
	e, stub, ck, csrf := sendOnlyEnv(t)
	on := url.Values{"send_only": {"1"}, "confirm_delete": {"1"}}
	submitForm(t, e, ck, csrf, "/ui/devices/d_work/send-only", on)
	resp, body := submitForm(t, e, ck, csrf, "/admin/settings/service-number", url.Values{"device_id": {"d_work"}})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, body, "That number is send only")
	id, _, err := e.st.Setting(context.Background(), store.SettingServiceDeviceID)
	require.NoError(t, err)
	require.Empty(t, id)
	require.NotContains(t, get(t, e, ck, "/admin/settings"), `value="d_work"`, "not offered either")

	submitForm(t, e, ck, csrf, "/ui/devices/d_work/send-only", url.Values{})
	resp, _ = submitForm(t, e, ck, csrf, "/admin/settings/service-number", url.Values{"device_id": {"d_work"}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.NotContains(t, get(t, e, ck, "/"), `data-open-dialog="send-only-d_work"`, "not offered for the sign-in number")
	require.NotContains(t, get(t, e, ck, "/ui/devices/d_work/link"), "send-only")
	resp, body = submitForm(t, e, ck, csrf, "/ui/devices/d_work/send-only", on)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Contains(t, body, "sign-in number")
	require.False(t, stub.sendOnly("d_work"))
}

// The link dialog opens over the list, which has a dialog of its own for the
// same number: the menu finds that one by id.
func TestSendOnlyIDsDoNotClashOnOnePage(t *testing.T) {
	e, _, ck, _ := sendOnlyEnv(t)
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(` id="([^"]*send-only[^"]*)"`).FindAllStringSubmatch(
		get(t, e, ck, "/")+get(t, e, ck, "/ui/devices/d_work/link"), -1) {
		require.False(t, seen[m[1]], m[1])
		seen[m[1]] = true
	}
	require.NotEmpty(t, seen)
}

func TestChoosingTheSigninNumberWaitsForASendOnlyChange(t *testing.T) {
	e, stub, ck, csrf := sendOnlyEnv(t)
	owners.SigninNumberMu.Lock()
	done := make(chan int, 1)
	go func() {
		resp, _ := submitForm(t, e, ck, csrf, "/admin/settings/service-number", url.Values{"device_id": {"d_work"}})
		done <- resp.StatusCode
	}()
	select {
	case <-done:
		owners.SigninNumberMu.Unlock()
		t.Fatal("chosen while a number was being made send only")
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, stub.SetSendOnly(context.Background(), "d_work", domainDevice.SendOnlyChange{On: true, ConfirmDelete: true}))
	owners.SigninNumberMu.Unlock()
	require.Equal(t, http.StatusBadRequest, <-done)
	id, _, err := e.st.Setting(context.Background(), store.SettingServiceDeviceID)
	require.NoError(t, err)
	require.Empty(t, id)
}
