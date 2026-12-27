package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// numberKey gives a user a linked number and a key that only covers it.
func numberKey(t *testing.T, st *Store) (*User, string, *APIKey) {
	t.Helper()
	ctx := context.Background()
	u, err := st.CreateUser(ctx, "+27825550101")
	require.NoError(t, err)
	require.NoError(t, st.SetOwner(ctx, "d_one", u.ID))
	require.NoError(t, st.RecordIdentity(ctx, "d_one", "27825550101", ""))
	raw, k, err := st.CreateNumberAPIKey(ctx, u.ID, "JoynUs", "d_one")
	require.NoError(t, err)
	return u, raw, k
}

func TestNumberKeyNamesItsNumberAndCarriesNoAdminRights(t *testing.T) {
	st := openTest(t)
	u, raw, k := numberKey(t, st)
	got, key, err := st.UserByAPIKey(context.Background(), raw)
	require.NoError(t, err)
	require.Equal(t, u.ID, got.ID)
	require.True(t, got.OneNumber)
	require.Equal(t, ScopeNumber, key.Scope)
	require.Equal(t, "d_one", key.DeviceID)
	require.Equal(t, "27825550101", key.DevicePhone)
	require.Equal(t, "JoynUs", key.Name)
	list, err := st.APIKeysOf(context.Background(), u.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, []string{k.ID, ScopeNumber, "d_one", "27825550101"}, []string{list[0].ID, list[0].Scope, list[0].DeviceID, list[0].DevicePhone})
}

// A release from before these keys looks a key up by its plain hash and calls
// every scope it does not know a full key. It must not find this one.
func TestAnOlderReleaseCannotFindANumberKey(t *testing.T) {
	st := openTest(t)
	_, raw, _ := numberKey(t, st)
	var n int
	require.NoError(t, st.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE key_hash = ?`, HashToken(raw)).Scan(&n))
	require.Zero(t, n)
}

func TestNumberKeyDiesWithItsNumber(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		do    func(*Store, string) error
		alive bool
	}{
		"the number is removed":            {func(s *Store, _ string) error { return s.RemoveOwner(ctx, "d_one") }, false},
		"another number is linked":         {func(s *Store, _ string) error { return s.RecordIdentity(ctx, "d_one", "27825550199", "") }, false},
		"another number was signed out":    {func(s *Store, _ string) error { return s.MarkSignedOut(ctx, "d_one", "27825550199", "") }, false},
		"another account takes the slot":   {func(s *Store, other string) error { return s.SetOwner(ctx, "d_one", other) }, false},
		"the phone signs it out":           {func(s *Store, _ string) error { return s.MarkSignedOut(ctx, "d_one", "27825550101", "") }, true},
		"the same number is linked again":  {func(s *Store, _ string) error { return s.RecordIdentity(ctx, "d_one", "27825550101", "New name") }, true},
		"another slot of theirs goes away": {func(s *Store, _ string) error { return s.RemoveOwner(ctx, "d_two") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			st := openTest(t)
			u, raw, _ := numberKey(t, st)
			require.NoError(t, st.SetOwner(ctx, "d_two", u.ID))
			other, err := st.CreateUser(ctx, "+27825550102")
			require.NoError(t, err)
			plain, _, err := st.CreateAPIKey(ctx, u.ID, "ordinary")
			require.NoError(t, err)

			if err := tc.do(st, other.ID); err != nil {
				require.Equal(t, "another account takes the slot", name)
				_, err = st.db.Exec(`UPDATE device_owners SET user_id = ? WHERE device_id = 'd_one'`, other.ID)
				require.NoError(t, err)
			}
			_, _, err = st.UserByAPIKey(ctx, raw)
			if tc.alive {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrNotFound)
				// For good: putting things back does not bring it to life.
				_, err = st.db.Exec(`INSERT OR REPLACE INTO device_owners (device_id, user_id, created_at, last_phone) VALUES ('d_one', ?, ?, '27825550101')`, u.ID, st.now())
				require.NoError(t, err)
				_, _, err = st.UserByAPIKey(ctx, raw)
				require.ErrorIs(t, err, ErrNotFound)
			}
			_, _, err = st.UserByAPIKey(ctx, plain)
			require.NoError(t, err, "ordinary keys are not touched")
		})
	}
}

func TestNumberKeyNeedsALinkedNumberOfYourOwn(t *testing.T) {
	ctx := context.Background()
	st := openTest(t)
	u, _, _ := numberKey(t, st)
	other, err := st.CreateUser(ctx, "+27825550102")
	require.NoError(t, err)
	require.NoError(t, st.SetOwner(ctx, "d_blank", u.ID))
	for _, c := range [][2]string{{other.ID, "d_one"}, {u.ID, "d_none"}, {u.ID, ""}, {u.ID, "d_blank"}} {
		_, _, err := st.CreateNumberAPIKey(ctx, c[0], "x", c[1])
		require.ErrorIs(t, err, ErrNotFound, c[1])
	}
	for i := 1; i < MaxAPIKeysPerUser; i++ {
		_, _, err := st.CreateAPIKey(ctx, u.ID, "more")
		require.NoError(t, err)
	}
	_, _, err = st.CreateNumberAPIKey(ctx, u.ID, "x", "d_one")
	require.ErrorIs(t, err, ErrTooManyKeys, "counts toward the limit")
}
