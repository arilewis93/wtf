package chatstorage

import (
	"bytes"
	"testing"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// One damaged row must not hide every other number: that kept the health check
// failing, and the server restarting, for good.
func TestADamagedDeviceRowDoesNotStopTheOthers(t *testing.T) {
	repo := newTestSQLiteRepository(t)
	now := time.Now()
	for _, id := range []string{"d_ok", "d_nulls", "d_notime"} {
		require.NoError(t, repo.SaveDeviceRecord(&domainChatStorage.DeviceRecord{DeviceID: id, DisplayName: "n",
			JID: "2782" + id + "@s.whatsapp.net", ADJID: "2782" + id + ":3@s.whatsapp.net", CreatedAt: now, UpdatedAt: now}))
	}
	exec := func(q string) {
		t.Helper()
		_, err := repo.db.Exec(q)
		require.NoError(t, err)
	}
	exec(`UPDATE devices SET display_name = NULL, ad_jid = NULL WHERE device_id = 'd_nulls'`)
	exec(`UPDATE devices SET created_at = NULL, send_only = 1 WHERE device_id = 'd_notime'`)
	exec(`INSERT INTO devices (device_id, jid, created_at) VALUES (NULL, '27825550199@s.whatsapp.net', CURRENT_TIMESTAMP)`)

	var logs bytes.Buffer
	was := logrus.StandardLogger().Out
	logrus.SetOutput(&logs)
	records, err := repo.ListDeviceRecords()
	logrus.SetOutput(was)
	require.NoError(t, err)
	require.Len(t, records, 4)
	got := map[string]*domainChatStorage.DeviceRecord{}
	for _, r := range records {
		got[r.DeviceID] = r
	}
	require.False(t, got["d_ok"].Unreadable)
	require.False(t, got["d_nulls"].Unreadable, "a missing text is an empty one")
	require.Equal(t, "2782d_nulls@s.whatsapp.net", got["d_nulls"].JID)
	require.Empty(t, got["d_nulls"].DisplayName)

	bad := got["d_notime"]
	require.True(t, bad.Unreadable)
	require.Equal(t, "2782d_notime@s.whatsapp.net", bad.JID, "whose it is, is still known")
	require.Equal(t, "2782d_notime:3@s.whatsapp.net", bad.ADJID)
	require.True(t, bad.SendOnly)
	require.True(t, got[""].Unreadable, "nobody can ask for a row without an id")
	require.Equal(t, "27825550199@s.whatsapp.net", got[""].JID)

	require.Contains(t, logs.String(), "d_notime")
	require.NotContains(t, logs.String(), "2782")

	exec(`UPDATE devices SET jid = NULL WHERE device_id = 'd_nulls'`)
	one, err := repo.GetDeviceRecord("d_nulls")
	require.NoError(t, err)
	require.Empty(t, one.JID)
	exec(`UPDATE devices SET ad_jid = 'x' WHERE device_id = 'd_nulls'`)
	one, err = repo.GetDeviceRecordByJID("x")
	require.NoError(t, err)
	require.Equal(t, "d_nulls", one.DeviceID)
}

func TestADamagedRowsNumberIsNotLoggedWhenItIsItsID(t *testing.T) {
	repo := newTestSQLiteRepository(t)
	_, err := repo.db.Exec(`INSERT INTO devices (device_id, created_at) VALUES ('27825550199@s.whatsapp.net', NULL)`)
	require.NoError(t, err)
	var logs bytes.Buffer
	was := logrus.StandardLogger().Out
	logrus.SetOutput(&logs)
	_, err = repo.ListDeviceRecords()
	logrus.SetOutput(was)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "cannot be read")
	require.NotContains(t, logs.String(), "2782")
}
