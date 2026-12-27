package auth

import (
	"context"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
)

type ctxKey struct{}

func WithUser(ctx context.Context, u *store.User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

func UserFrom(ctx context.Context) (*store.User, bool) {
	u, ok := ctx.Value(ctxKey{}).(*store.User)
	return u, ok && u != nil
}

type actorKey struct{}

// WithActor marks ctx as an action an admin is taking on the context's user's
// behalf (the user in WithUser is the one acted on). Audit lines read it to
// name who did it. It grants nothing: ownership checks still use WithUser.
func WithActor(ctx context.Context, admin *store.User) context.Context {
	return context.WithValue(ctx, actorKey{}, admin)
}

func ActorFrom(ctx context.Context) (*store.User, bool) {
	u, ok := ctx.Value(actorKey{}).(*store.User)
	return u, ok && u != nil
}

type keyScopeKey struct{}

// WithKeyScope marks ctx as authenticated by an API key of this scope
// (store.ScopeFull or store.ScopeProvisioning). APIKey() sets it for every
// key-authenticated request; a cookie session never sets it at all, so
// KeyScopeFrom reports false for an ordinary signed-in person.
func WithKeyScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, keyScopeKey{}, scope)
}

// KeyScopeFrom mirrors UserFrom: it reports the scope an API key
// authenticated this request with, or ("", false) when the request was not
// authenticated by a key at all (a cookie session, or nothing).
func KeyScopeFrom(ctx context.Context) (string, bool) {
	s, ok := ctx.Value(keyScopeKey{}).(string)
	return s, ok && s != ""
}

type apiKeyKey struct{}

// WithAPIKey is WithKeyScope with the whole key: which one it is, its name.
func WithAPIKey(ctx context.Context, k *store.APIKey) context.Context {
	return context.WithValue(WithKeyScope(ctx, k.Scope), apiKeyKey{}, k)
}

// APIKeyFrom returns the key that authenticated this request, if one did.
func APIKeyFrom(ctx context.Context) (*store.APIKey, bool) {
	k, ok := ctx.Value(apiKeyKey{}).(*store.APIKey)
	return k, ok && k != nil
}

type onlyDeviceKey struct{}

// withOnlyDevice confines ctx to one number. OneNumberKey sets it on the
// requests it lets through.
func withOnlyDevice(ctx context.Context, deviceID string) context.Context {
	return context.WithValue(ctx, onlyDeviceKey{}, deviceID)
}

// OnlyDevice returns the one number a one-number key confines this request to.
func OnlyDevice(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(onlyDeviceKey{}).(string)
	return id, ok
}

// MayUseDevice is false for every number but its own on a one-number key's
// request, and true otherwise. It grants nothing: ownership is checked too.
func MayUseDevice(ctx context.Context, deviceID string) bool {
	id, ok := OnlyDevice(ctx)
	return !ok || id == deviceID
}

// ScopeIsRestricted reports whether scope is confined to the one
// purpose-built endpoint it was minted for (web.MountAdminAPI) and must be
// refused by every OTHER entry point into this service - today that is the
// REST gate chain (RefuseProvisioningScope, right after MountAdminAPI in
// runtime.go) and /mcp (mcpauth.Middleware) alike. Only an ordinary key
// (store.ScopeFull) is free of it, so a scope nobody has thought about here is
// refused; both call this one function rather than each
// keeping its own copy of the rule, so a third entry point added later
// (another bearer-token guard, say) inherits the restriction by calling it
// too, instead of silently reopening the hole a copy-pasted check would.
func ScopeIsRestricted(scope string) bool {
	return scope != store.ScopeFull
}
