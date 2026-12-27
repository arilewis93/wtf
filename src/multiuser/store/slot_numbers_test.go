package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Whoever had a number may still have messages kept under it, whatever number
// their slot holds now.
func TestASlotsEarlierNumbersAreRemembered(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "accounts.db")
	st, err := Open(path)
	require.NoError(t, err)
	ann, err := st.CreateUser(ctx, "+27825550101")
	require.NoError(t, err)
	ben, err := st.CreateUser(ctx, "+27825550102")
	require.NoError(t, err)
	require.NoError(t, st.SetOwner(ctx, "d_ann", ann.ID))
	require.NoError(t, st.SetOwner(ctx, "d_ben", ben.ID))
	had := func(u *User, phone string) bool {
		t.Helper()
		ids, had, err := st.OthersSlots(ctx, u.ID, phone)
		require.NoError(t, err)
		require.Len(t, ids, 1)
		return had
	}
	require.False(t, had(ann, "111"))
	require.NoError(t, st.RecordIdentity(ctx, "d_ben", "111", "Ben"))
	require.NoError(t, st.RecordIdentity(ctx, "d_ben", "111", "Ben")) // every connect says so again
	require.NoError(t, st.MarkSignedOut(ctx, "d_ben", "", ""))
	require.True(t, had(ann, "111"))
	require.NoError(t, st.RecordIdentity(ctx, "d_ben", "222", "Ben"))
	require.NoError(t, st.MarkSignedOut(ctx, "d_ben", "333", ""))
	for _, phone := range []string{"111", "222", "333"} {
		require.True(t, had(ann, phone), phone)
		require.False(t, had(ben, phone), "his own do not count against him")
	}
	require.False(t, had(ann, ""))
	require.False(t, had(ann, "444"))

	// A database from before this was kept knows each slot's last number.
	for _, q := range []string{`DROP TRIGGER slot_number_noted`, `DROP TABLE slot_numbers`} {
		_, err = st.db.Exec(q)
		require.NoError(t, err)
	}
	_, err = st.db.Exec(`UPDATE wtf_schema SET version = version - 3`)
	require.NoError(t, err)
	require.NoError(t, st.Close())
	st, err = Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.True(t, had(ann, "333"))
	require.False(t, had(ann, "111"))
	require.NoError(t, st.RecordIdentity(ctx, "d_ben", "555", ""))
	require.True(t, had(ann, "333"))
	require.True(t, had(ann, "555"))

	// It goes with the slot.
	require.NoError(t, st.RemoveOwner(ctx, "d_ben"))
	var left int
	require.NoError(t, st.db.QueryRow(`SELECT COUNT(*) FROM slot_numbers`).Scan(&left))
	require.Zero(t, left)
}
