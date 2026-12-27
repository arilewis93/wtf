package web

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/auth"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	"github.com/gofiber/fiber/v3"
)

var errTwoKinds = errors.New("a key is for provisioning or for one number")

// apiKeyView is one key as the Account page lists it: never the key itself,
// only its name and the few characters that tell keys apart.
type apiKeyView struct {
	ID       string
	Name     string
	Shown    string // "wtfk_AbC123…"
	Added    string
	LastUsed string // "never" when unused
	Scope    string
	DeviceID string // the one number it sends from (store.ScopeNumber)
	Phone    string // that number
}

func apiKeyViews(list []store.APIKey) []apiKeyView {
	out := make([]apiKeyView, 0, len(list))
	for _, k := range list {
		created := k.CreatedAt
		out = append(out, apiKeyView{
			ID: k.ID, Name: k.Name, Shown: store.APIKeyPrefix + k.Prefix + "…",
			Added: humanAgo(&created), LastUsed: humanAgo(k.LastUsedAt),
			Scope: k.Scope, DeviceID: k.DeviceID, Phone: k.DevicePhone,
		})
	}
	return out
}

// apiKeysData is what account.html needs for the API keys card.
func apiKeysData(c fiber.Ctx, d Deps, userID string) (map[string]any, error) {
	list, err := d.Store.APIKeysOf(c.Context(), userID)
	if err != nil {
		return nil, err
	}
	numbers, err := keyNumbers(c.Context(), d, userID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"Numbers": numbers,
		"Keys":    apiKeyViews(list),
		"Max":     store.MaxAPIKeysPerUser,
		"AtLimit": len(list) >= store.MaxAPIKeysPerUser,
	}, nil
}

// keyNumber is one number the New key form can confine a key to.
type keyNumber struct{ ID, Phone, Label string }

// keyNumbers lists the person's linked numbers, by number.
func keyNumbers(ctx context.Context, d Deps, userID string) ([]keyNumber, error) {
	slots, err := d.Store.SlotsOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	labels, err := d.Store.LabelsOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := []keyNumber{}
	for id, sl := range slots {
		if sl.LastPhone != "" && sl.SignedOutAt == nil {
			out = append(out, keyNumber{ID: id, Phone: sl.LastPhone, Label: labels[id]})
		}
	}
	slices.SortFunc(out, func(a, b keyNumber) int { return strings.Compare(a.Phone+a.ID, b.Phone+b.ID) })
	return out, nil
}

// mountAPIKeys registers the personal API key actions on the Account page.
// They are page routes: a session cookie and its CSRF token only. An API
// key never reaches them (the key loader sits on the REST API gate, after
// these routes), so a key cannot mint or revoke keys. Every action works on
// the signed-in user's own keys; another user's key id is a 404.
func mountAPIKeys(app *fiber.App, d Deps) {
	page := d.Auth.RequirePage()
	csrf := d.Auth.VerifyCSRF()

	app.Post("/account/api-keys", page, csrf, func(c fiber.Ctx) error {
		u, _ := userOf(c)
		name := strings.Clone(c.FormValue("name")) // fiber form values alias a reused buffer
		// The posted flag is never trusted alone: only a caller this request
		// itself proves is a superadmin can mint a provisioning-scoped key.
		// Anyone else ticking it (by hand or by editing the form) silently
		// gets an ordinary key instead, exactly as if they had left it blank.
		number := strings.Clone(c.FormValue("number")) // "" for a key that can do everything
		var raw string
		var k *store.APIKey
		var err error
		if number != "" && c.FormValue("provisioning") != "" {
			err = errTwoKinds
		} else if number != "" {
			// A number that cannot be used is an error, never a wider key.
			raw, k, err = d.Store.CreateNumberAPIKey(c.Context(), u.ID, name, number)
		} else if c.FormValue("provisioning") != "" && d.Auth.IsSuperadmin(u) {
			raw, k, err = d.Store.CreateProvisioningAPIKey(c.Context(), u.ID, name)
		} else {
			raw, k, err = d.Store.CreateAPIKey(c.Context(), u.ID, name)
		}
		if err != nil {
			msg := ""
			switch {
			case errors.Is(err, store.ErrInvalid):
				msg = "Give the key a name of up to 60 characters."
			case errors.Is(err, store.ErrTooManyKeys):
				msg = "You already have 10 keys. Revoke one to make another."
			case errors.Is(err, store.ErrNotFound):
				msg = "That number isn't linked. Choose another."
			case errors.Is(err, errTwoKinds):
				msg = "A provisioning key can't send from a number. Choose one or the other."
			default:
				return err
			}
			numbers, err := keyNumbers(c.Context(), d, u.ID)
			if err != nil {
				return err
			}
			return d.render(c, fiber.StatusOK, "new_key.html", "", map[string]any{"Name": name, "Error": msg, "Number": number, "Numbers": numbers})
		}
		_ = d.Store.Audit(c.Context(), store.AuditEvent{UserID: u.ID, Action: "api_key_created", IP: c.IP()})
		return d.render(c, fiber.StatusOK, "new_key.html", "", map[string]any{"Key": raw, "Name": k.Name, "Phone": k.DevicePhone})
	})

	app.Post("/account/api-keys/:id/revoke", page, csrf, func(c fiber.Ctx) error {
		u, _ := userOf(c)
		if err := d.Store.RevokeAPIKey(c.Context(), u.ID, c.Params("id")); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fiber.ErrNotFound
			}
			return err
		}
		_ = d.Store.Audit(c.Context(), store.AuditEvent{UserID: u.ID, Action: "api_key_revoked", IP: c.IP()})
		return c.Redirect().Status(fiber.StatusSeeOther).To("/account")
	})
}

// MountRevokeOwnKey registers DELETE /api-keys/current: the key that makes the
// call is revoked, whatever its scope. A cookie session has no key to end.
func MountRevokeOwnKey(r fiber.Router, d Deps) {
	r.Delete("/api-keys/current", func(c fiber.Ctx) error {
		key, ok := auth.APIKeyFrom(c.Context())
		if !ok {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"status": fiber.StatusBadRequest, "code": "NO_API_KEY",
				"message": "This request has no API key to revoke. Call it with the key itself.",
			})
		}
		// Already revoked by someone else a moment ago is just as gone.
		if err := d.Store.RevokeAPIKey(c.Context(), key.UserID, key.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		_ = d.Store.Audit(c.Context(), store.AuditEvent{UserID: key.UserID, Action: "api_key_revoked", IP: c.IP()})
		return c.JSON(fiber.Map{"status": fiber.StatusOK, "code": "SUCCESS", "message": "API key revoked", "results": fiber.Map{"name": key.Name}})
	})
}

// provisionedKeyName names the key made for an account over the API after the
// key that asked for it, so each app's keys can be told apart in the list.
func provisionedKeyName(ctx context.Context) string {
	if key, ok := auth.APIKeyFrom(ctx); ok {
		return key.Name
	}
	return "provisioned"
}
