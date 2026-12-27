package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// APIKeyPrefix starts every personal API key, so a key is recognisable in a
// header, a log scanner or a leaked file.
const APIKeyPrefix = "wtfk_"

// ScopeFull is an ordinary personal key: it can do everything its owner can
// do with their own numbers. Every key made before scope existed, and every
// key CreateAPIKey makes, is this scope.
const ScopeFull = "full"

// ScopeProvisioning is a narrow key, minted only by a superadmin
// (CreateProvisioningAPIKey), good for exactly one thing: the combined
// create-user-and-mint-its-key endpoint. Every other route refuses it,
// enforced by registration order in the REST gate chain
// (multiuser/runtime.go), not by a check this package could forget to add.
const ScopeProvisioning = "provisioning"

// ScopeNumber is a key for one linked number (CreateNumberAPIKey): it can
// send from that number and little else, and it never carries its owner's
// admin rights. auth.Manager.OneNumberKey is the one place that says what it
// may do. It dies when the number is removed or the slot gets another number.
const ScopeNumber = "number"

// numberKeyHash prefixes the stored hash of a one-number key. A release from
// before ScopeNumber looks keys up by the plain hash and would take this one
// for a full key; it cannot find it.
const numberKeyHash = "number:"

// MaxAPIKeysPerUser is how many live keys one person may hold.
const MaxAPIKeysPerUser = 10

// MaxAPIKeyNameLen is the longest key name, in characters.
const MaxAPIKeyNameLen = 60

// apiKeyTouchEvery throttles last-used writes to one per key per interval.
const apiKeyTouchEvery = 5 * time.Minute

// ErrTooManyKeys is returned when the user already holds MaxAPIKeysPerUser live keys.
var ErrTooManyKeys = errors.New("too many API keys")

// APIKey is a key as listed; the raw key exists only in CreateAPIKey's result.
type APIKey struct {
	ID     string
	UserID string
	Prefix string // the first 6 characters after APIKeyPrefix, for display
	Name   string
	Scope  string // ScopeFull, ScopeProvisioning or ScopeNumber
	// DeviceID and DevicePhone are set for ScopeNumber only.
	DeviceID    string
	DevicePhone string
	CreatedAt   time.Time
	LastUsedAt  *time.Time
}

// CreateAPIKey makes an ordinary, full-scope key for userID and returns the
// raw key, which is never stored or shown again. The live-key count and the
// insert are one statement, so concurrent creates cannot take a user past
// MaxAPIKeysPerUser.
func (s *Store) CreateAPIKey(ctx context.Context, userID, name string) (string, *APIKey, error) {
	return s.createAPIKey(ctx, userID, name, ScopeFull, "", "")
}

// CreateProvisioningAPIKey makes a provisioning-scoped key for userID: the
// same shape and the same limits as CreateAPIKey, but a key every other
// route refuses outright (see ScopeProvisioning). The account page's
// new-key route is the only caller, and only when the person signed in is a
// superadmin.
func (s *Store) CreateProvisioningAPIKey(ctx context.Context, userID, name string) (string, *APIKey, error) {
	return s.createAPIKey(ctx, userID, name, ScopeProvisioning, "", "")
}

// CreateNumberAPIKey makes a key for one of userID's linked numbers (see
// ScopeNumber). A slot that is not theirs, or holds no number, is ErrNotFound.
func (s *Store) CreateNumberAPIKey(ctx context.Context, userID, name, deviceID string) (string, *APIKey, error) {
	var phone string
	err := s.db.QueryRowContext(ctx, `SELECT last_phone FROM device_owners WHERE device_id = ? AND user_id = ? AND last_phone <> ''`,
		deviceID, userID).Scan(&phone)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, err
	}
	return s.createAPIKey(ctx, userID, name, ScopeNumber, deviceID, phone)
}

func (s *Store) createAPIKey(ctx context.Context, userID, name, scope, deviceID, phone string) (string, *APIKey, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxAPIKeyNameLen {
		return "", nil, ErrInvalid
	}
	raw := APIKeyPrefix + NewToken()
	k := &APIKey{
		ID:        newID("k_"),
		UserID:    userID,
		Prefix:    raw[len(APIKeyPrefix) : len(APIKeyPrefix)+6],
		Name:      name,
		Scope:     scope,
		CreatedAt: s.now(),

		DeviceID: deviceID, DevicePhone: phone,
	}
	hash := HashToken(raw)
	if scope == ScopeNumber {
		hash = numberKeyHash + hash
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO api_keys (id, user_id, key_hash, prefix, name, scope, created_at, device_id, device_phone)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE (SELECT COUNT(*) FROM api_keys WHERE user_id = ? AND revoked_at IS NULL) < ?`,
		k.ID, userID, hash, k.Prefix, k.Name, k.Scope, k.CreatedAt, deviceID, phone, userID, MaxAPIKeysPerUser)
	if err != nil {
		return "", nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", nil, err
	} else if n != 1 {
		return "", nil, ErrTooManyKeys
	}
	return raw, k, nil
}

// APIKeysOf lists the user's live keys, newest first.
func (s *Store) APIKeysOf(ctx context.Context, userID string) ([]APIKey, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, user_id, prefix, name, scope, device_id, device_phone, created_at, last_used_at FROM api_keys
		 WHERE user_id = ? AND revoked_at IS NULL ORDER BY created_at DESC, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		var k APIKey
		var last sql.NullTime
		if err := rows.Scan(&k.ID, &k.UserID, &k.Prefix, &k.Name, &k.Scope, &k.DeviceID, &k.DevicePhone, &k.CreatedAt, &last); err != nil {
			return nil, err
		}
		if last.Valid {
			t := last.Time
			k.LastUsedAt = &t
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeAPIKey revokes one of the user's live keys. A key that is not the
// user's, or not live, is ErrNotFound: the same answer as a key that never was.
func (s *Store) RevokeAPIKey(ctx context.Context, userID, keyID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE api_keys SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		s.now(), keyID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeAllAPIKeys revokes every live key the user holds.
func (s *Store) RevokeAllAPIKeys(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE api_keys SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, s.now(), userID)
	return err
}

// UserByAPIKey returns the owner of a live key and the key. Anything else (no
// prefix, unknown, revoked, or a one-number key whose number is no longer that
// person's) is ErrNotFound. The user's status is the caller's to check: it is
// read fresh here on every call.
func (s *Store) UserByAPIKey(ctx context.Context, raw string) (*User, *APIKey, error) {
	if !strings.HasPrefix(raw, APIKeyPrefix) || len(raw) == len(APIKeyPrefix) {
		return nil, nil, ErrNotFound
	}
	var k APIKey
	hash := HashToken(raw)
	row := s.db.QueryRowContext(ctx,
		`SELECT k.id, k.name, k.scope, k.device_id, k.device_phone, u.id, u.phone, u.status, u.max_devices, u.created_at, u.last_login_at
		 FROM api_keys k JOIN users u ON u.id = k.user_id
		 WHERE k.revoked_at IS NULL AND (
			(k.key_hash = ? AND k.scope <> ?)
			OR (k.key_hash = ? AND k.scope = ? AND EXISTS (SELECT 1 FROM device_owners o
				WHERE o.device_id = k.device_id AND o.user_id = k.user_id AND o.last_phone = k.device_phone)))`,
		hash, ScopeNumber, numberKeyHash+hash, ScopeNumber)
	var u User
	var last sql.NullTime
	err := row.Scan(&k.ID, &k.Name, &k.Scope, &k.DeviceID, &k.DevicePhone, &u.ID, &u.Phone, &u.Status, &u.MaxDevices, &u.CreatedAt, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if last.Valid {
		t := last.Time
		u.LastLoginAt = &t
	}
	k.UserID, u.OneNumber = u.ID, k.Scope == ScopeNumber
	return &u, &k, nil
}

// TouchAPIKey records that a key was used, at most once per key every five
// minutes, so a busy script does not write on every request.
func (s *Store) TouchAPIKey(ctx context.Context, keyID string) error {
	now := s.now()
	_, err := s.db.ExecContext(ctx,
		`UPDATE api_keys SET last_used_at = ?
		 WHERE id = ? AND (last_used_at IS NULL OR last_used_at <= ?)`,
		now, keyID, now.Add(-apiKeyTouchEvery))
	return err
}
