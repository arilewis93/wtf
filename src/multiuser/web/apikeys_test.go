package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	"github.com/stretchr/testify/require"
)

var rawKeyRe = regexp.MustCompile(store.APIKeyPrefix + `[A-Za-z0-9_-]{43}`)

func createKey(t *testing.T, e *env, ck *http.Cookie, name string) (*http.Response, string) {
	t.Helper()
	return postForm(t, e, ck, "/account/api-keys", url.Values{"csrf": {csrfFor(t, e, ck)}, "name": {name}})
}

// createKeyAskingForProvisioning posts the new-key form with the
// "provisioning" checkbox ticked, the same as a superadmin's browser would
// send it. Whether the resulting key is actually provisioning-scoped depends
// on the caller: the route must decide that itself from who is signed in,
// never from this flag alone.
func createKeyAskingForProvisioning(t *testing.T, e *env, ck *http.Cookie, name string) (*http.Response, string) {
	t.Helper()
	return postForm(t, e, ck, "/account/api-keys",
		url.Values{"csrf": {csrfFor(t, e, ck)}, "name": {name}, "provisioning": {"on"}})
}

// Behaviour + security: the raw key is in the create response, works, and is
// never shown again; the list shows only its name and prefix.
func TestCreateKeyShowsItOnce(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	resp, body := createKey(t, e, ck, "Laptop script")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw := rawKeyRe.FindString(body)
	require.NotEmpty(t, raw, "the new key is shown")
	require.Contains(t, body, "You won't see it again")
	require.Contains(t, body, "https://wtf.onrender.com/devices", "the usage line names this server")
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))

	u, _, err := e.st.UserByAPIKey(context.Background(), raw)
	require.NoError(t, err)
	require.Equal(t, me, u.ID)

	_, page := fetchPage(t, e, ck, "/account")
	require.NotContains(t, page, raw)
	require.NotContains(t, page, raw[len(store.APIKeyPrefix)+6:], "not even the secret part")
	require.Contains(t, page, "Laptop script")
	require.Contains(t, page, raw[:len(store.APIKeyPrefix)+6], "the display prefix")
	require.Contains(t, page, "1 key")
}

func TestCreateKeyNeedsAName(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	resp, body := createKey(t, e, ck, "   ")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, body, `class="form-error"`)
	require.Empty(t, rawKeyRe.FindString(body))
	keys, _ := e.st.APIKeysOf(context.Background(), me)
	require.Empty(t, keys)
}

func TestCreateKeyNeedsCSRF(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	resp, _ := postForm(t, e, ck, "/account/api-keys", url.Values{"name": {"x"}})
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	keys, _ := e.st.APIKeysOf(context.Background(), me)
	require.Empty(t, keys)
}

// Shape (F2): Revoke opens a confirm dialog; nothing on the page posts to a
// revoke URL directly.
func TestRevokeAsksFirst(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	_, k, err := e.st.CreateAPIKey(context.Background(), me, "Laptop script")
	require.NoError(t, err)
	_, page := fetchPage(t, e, ck, "/account")
	require.Contains(t, page, `data-open-dialog="revoke-key"`)
	require.Contains(t, page, `data-dialog-action="/account/api-keys/`+k.ID+`/revoke"`)
	require.NotContains(t, page, ` action="/account/api-keys/`+k.ID+`/revoke"`, "no form posts there directly")
	require.Contains(t, page, `id="revoke-key"`)
}

func TestRevokeOwnKey(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	raw, k, err := e.st.CreateAPIKey(context.Background(), me, "k")
	require.NoError(t, err)
	resp, _ := postForm(t, e, ck, "/account/api-keys/"+k.ID+"/revoke", url.Values{"csrf": {csrfFor(t, e, ck)}})
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Equal(t, "/account", resp.Header.Get("Location"))
	_, _, err = e.st.UserByAPIKey(context.Background(), raw)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// Security: another user's key id is a 404 and their key keeps working.
func TestRevokeAnotherUsersKeyIs404(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, _ := signedIn(t, e, "+27825550101")
	_, them := signedIn(t, e, "+27825550102")
	raw, k, err := e.st.CreateAPIKey(context.Background(), them, "theirs")
	require.NoError(t, err)
	resp, _ := postForm(t, e, ck, "/account/api-keys/"+k.ID+"/revoke", url.Values{"csrf": {csrfFor(t, e, ck)}})
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/html", "a page route answers with a page")
	_, _, err = e.st.UserByAPIKey(context.Background(), raw)
	require.NoError(t, err)

	_, page := fetchPage(t, e, ck, "/account")
	require.NotContains(t, page, "theirs")
}

// V1: at the limit the New key button is hidden and the count says so.
func TestNewKeyHiddenAtTheLimit(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	_, page := fetchPage(t, e, ck, "/account")
	require.Contains(t, page, `data-open-dialog="new-key"`)
	require.Contains(t, page, "No API keys")
	for i := 0; i < store.MaxAPIKeysPerUser; i++ {
		_, _, err := e.st.CreateAPIKey(context.Background(), me, "k")
		require.NoError(t, err)
	}
	_, page = fetchPage(t, e, ck, "/account")
	require.NotContains(t, page, `data-open-dialog="new-key"`)
	require.Contains(t, page, "10 of 10 keys")

	resp, body := createKey(t, e, ck, "one more")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, body, `class="form-error"`)
	require.Empty(t, rawKeyRe.FindString(body))
}

// Security: an API key never reaches the key-management pages: a bearer key
// alone is an anonymous browser, sent to sign in.
func TestKeyPagesRefuseAPIKeyAuth(t *testing.T) {
	e := withDevices(t, &devStub{})
	_, me := signedIn(t, e, "+27825550101")
	raw, k, err := e.st.CreateAPIKey(context.Background(), me, "k")
	require.NoError(t, err)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/account"},
		{http.MethodPost, "/account/api-keys"},
		{http.MethodPost, "/account/api-keys/" + k.ID + "/revoke"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("name=x"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+raw)
		resp, _ := e.do(t, req)
		require.Equal(t, http.StatusSeeOther, resp.StatusCode, tc.path)
		require.True(t, strings.HasPrefix(resp.Header.Get("Location"), "/signin"), tc.path)
	}
	keys, _ := e.st.APIKeysOf(context.Background(), me)
	require.Len(t, keys, 1, "nothing created or revoked")
}

func TestKeyActionsAreAuditedWithoutTheKey(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	_, body := createKey(t, e, ck, "k")
	raw := rawKeyRe.FindString(body)
	keys, _ := e.st.APIKeysOf(context.Background(), me)
	_, _ = postForm(t, e, ck, "/account/api-keys/"+keys[0].ID+"/revoke", url.Values{"csrf": {csrfFor(t, e, ck)}})

	events, _, err := e.st.ListAudit(context.Background(), store.AuditQuery{UserID: me})
	require.NoError(t, err)
	var actions []string
	for _, ev := range events {
		actions = append(actions, ev.Action)
		require.NotContains(t, ev.Detail, raw[len(store.APIKeyPrefix):])
	}
	require.Contains(t, actions, "api_key_created")
	require.Contains(t, actions, "api_key_revoked")
}

// Shape: the checkbox that mints a provisioning-scoped key is offered only
// to a superadmin viewer, never to an ordinary one.
func TestProvisioningCheckboxShownOnlyToSuperadmin(t *testing.T) {
	e := withDevices(t, &devStub{})
	admin, _ := signedIn(t, e, "+27825550100")
	_, page := fetchPage(t, e, admin, "/account")
	require.Contains(t, page, `name="provisioning"`, "a superadmin is offered the checkbox")

	plain, _ := signedIn(t, e, "+27825550101")
	_, page = fetchPage(t, e, plain, "/account")
	require.NotContains(t, page, `name="provisioning"`, "an ordinary user never sees it")
}

// Security: posting the provisioning flag as a non-superadmin never makes a
// provisioning-scoped key - the flag is ignored and an ordinary (full-scope)
// key is made instead, exactly as an unchecked box would. There is no way to
// mint a provisioning key except as a superadmin, whatever the form carries.
func TestProvisioningFlagIsIgnoredForANonSuperadmin(t *testing.T) {
	e := withDevices(t, &devStub{})
	ck, me := signedIn(t, e, "+27825550101")
	resp, body := createKeyAskingForProvisioning(t, e, ck, "sneaky")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw := rawKeyRe.FindString(body)
	require.NotEmpty(t, raw, "a key is still made")

	_, key, err := e.st.UserByAPIKey(context.Background(), raw)
	require.NoError(t, err)
	require.Equal(t, store.ScopeFull, key.Scope, "never provisioning, whatever the form posted")

	keys, _ := e.st.APIKeysOf(context.Background(), me)
	require.Len(t, keys, 1)
}

// Behaviour: a superadmin ticking the checkbox really does get a
// provisioning-scoped key, and the raw key is shown once exactly like an
// ordinary one.
func TestSuperadminCheckboxMintsAProvisioningScopedKey(t *testing.T) {
	e := withDevices(t, &devStub{})
	admin, adminID := signedIn(t, e, "+27825550100")
	resp, body := createKeyAskingForProvisioning(t, e, admin, "ChattER provisioning")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw := rawKeyRe.FindString(body)
	require.NotEmpty(t, raw)

	_, key, err := e.st.UserByAPIKey(context.Background(), raw)
	require.NoError(t, err)
	require.Equal(t, store.ScopeProvisioning, key.Scope)

	keys, _ := e.st.APIKeysOf(context.Background(), adminID)
	require.Len(t, keys, 1)
}

// Behaviour: leaving the checkbox unticked, even as a superadmin, still
// makes an ordinary full-scope key - the checkbox is opt-in, never default.
func TestSuperadminWithoutTheCheckboxGetsAnOrdinaryKey(t *testing.T) {
	e := withDevices(t, &devStub{})
	admin, _ := signedIn(t, e, "+27825550100")
	resp, body := createKey(t, e, admin, "ordinary admin key")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw := rawKeyRe.FindString(body)
	require.NotEmpty(t, raw)

	_, key, err := e.st.UserByAPIKey(context.Background(), raw)
	require.NoError(t, err)
	require.Equal(t, store.ScopeFull, key.Scope)
}

// A key for one number is chosen where keys are made. Whatever goes wrong with
// the choice, the answer is an error, never a key that can do more.
func TestAKeyCanBeMadeForOneNumber(t *testing.T) {
	e := withDevices(t, &devStub{})
	ctx := context.Background()
	admin, me := signedIn(t, e, "+27825550100")
	_, them := signedIn(t, e, "+27825550101")
	for id, owner := range map[string]string{"d_mine": me, "d_blank": me, "d_out": me, "d_theirs": them} {
		require.NoError(t, e.st.SetOwner(ctx, id, owner))
	}
	require.NoError(t, e.st.RecordIdentity(ctx, "d_mine", "27825550111", ""))
	require.NoError(t, e.st.RecordIdentity(ctx, "d_theirs", "27825550122", ""))
	require.NoError(t, e.st.MarkSignedOut(ctx, "d_out", "27825550133", ""))

	_, page := fetchPage(t, e, admin, "/account")
	require.Contains(t, page, `<option value="d_mine">Only send from &#43;27 82 555 0111</option>`)
	for _, id := range []string{"d_blank", "d_out", "d_theirs"} {
		require.NotContains(t, page, `value="`+id+`"`, "only linked numbers of their own")
	}

	post := func(form url.Values) string {
		form.Set("csrf", csrfFor(t, e, admin))
		_, body := postForm(t, e, admin, "/account/api-keys", form)
		return body
	}
	for _, form := range []url.Values{
		{"name": {"x"}, "number": {"d_theirs"}}, {"name": {"x"}, "number": {"d_blank"}}, {"name": {"x"}, "number": {"d_none"}},
		{"name": {"x"}, "number": {"d_mine"}, "provisioning": {"on"}}, {"name": {" "}, "number": {"d_mine"}},
	} {
		body := post(form)
		require.Contains(t, body, `role="alert"`)
		require.NotContains(t, body, store.APIKeyPrefix)
	}
	require.Contains(t, post(url.Values{"name": {" "}, "number": {"d_mine"}}), `value="d_mine" selected`, "the choice is kept")
	keys, err := e.st.APIKeysOf(ctx, me)
	require.NoError(t, err)
	require.Empty(t, keys)

	body := post(url.Values{"name": {"JoynUs"}, "number": {"d_mine"}})
	require.Contains(t, body, "It only sends from &#43;27 82 555 0111.")
	_, key, err := e.st.UserByAPIKey(ctx, regexp.MustCompile(store.APIKeyPrefix+`[A-Za-z0-9_-]{20,}`).FindString(body))
	require.NoError(t, err)
	require.Equal(t, []string{store.ScopeNumber, "d_mine"}, []string{key.Scope, key.DeviceID})
	_, page = fetchPage(t, e, admin, "/account")
	require.Contains(t, page, "Only sends from &#43;27 82 555 0111")
}
