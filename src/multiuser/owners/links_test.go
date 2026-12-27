package owners

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// A duplicate that could not be logged out still stands, so nothing is settled
// or accepted for that number. Other numbers are.
func TestADuplicateThatStandsKeepsItsNumberUnsettled(t *testing.T) {
	x, scoped, _ := settleBench(t)
	first, second, other := "27820000001:3@s.whatsapp.net", "27820000001:9@s.whatsapp.net", "27820000002:4@s.whatsapp.net"
	links := map[string]string{"d_a1": first, "d_b1": second, "d_a2": other}
	scoped.LinkOf = func(id string) string { return links[id] }
	var paired []PairedDevice
	for id, jid := range links {
		paired = append(paired, PairedDevice{ID: id, JID: jid})
	}
	src := &fakePairs{devices: paired, logoutErr: errors.New("disk full")}
	require.ErrorContains(t, scoped.CheckLinks(context.Background(), src), "disk full")
	require.Equal(t, []string{"d_b1"}, src.loggedOut)
	for id, want := range map[string]string{"d_a1": "", "d_b1": "", "d_a2": other} {
		sl, err := x.st.SlotOf(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, want, sl.AcceptedJID, id)
	}
}
