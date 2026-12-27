package chatstorage

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
)

// WTF: send-only numbers. A number marked send only keeps nothing that was
// said, whoever tries to write it. The rule sits in the database itself, as one
// BEFORE INSERT trigger per table, rather than in each of the write methods and
// their callers: it is read in the same transaction as the write, so a message
// racing the switch cannot slip in, and a write method added later is covered.
// RAISE(IGNORE) drops the row without an error, so a send that reached WhatsApp
// is not reported as failed.

// sendOnlyTables hold what was said or to whom, each keyed by device_id. Never
// reorder or edit: each entry is a numbered migration. A new table needs its own
// migration appended to getMigrations
// (TestEveryDeviceTableHasTheSendOnlyGuardOrAReason fails until it has one).
var sendOnlyTables = []string{"messages", "chats", "message_reactions", "message_edits",
	"poll_definitions", "chatwoot_message_links", "chatwoot_forward_queue"}

const finishedScheduleStatuses = `('completed', 'failed', 'cancelled')`

func sendOnlyMigrations() []string {
	out := []string{`ALTER TABLE devices ADD COLUMN send_only BOOLEAN NOT NULL DEFAULT FALSE`}
	for _, table := range sendOnlyTables {
		out = append(out, `CREATE TRIGGER IF NOT EXISTS send_only_`+table+` BEFORE INSERT ON `+table+`
			WHEN EXISTS (SELECT 1 FROM devices d WHERE d.send_only = 1 AND NEW.device_id <> ''
				AND NEW.device_id IN (d.device_id, d.jid, d.ad_jid))
			BEGIN SELECT RAISE(IGNORE); END`)
	}
	// A scheduled send needs its text until it has run; after that it is history.
	return append(out, `CREATE TRIGGER IF NOT EXISTS send_only_scheduled_sends AFTER UPDATE OF status ON scheduled_sends
		WHEN NEW.status IN `+finishedScheduleStatuses+`
			AND EXISTS (SELECT 1 FROM devices d WHERE d.send_only = 1 AND NEW.device_id IN (d.device_id, d.jid, d.ad_jid))
		BEGIN UPDATE scheduled_sends SET payload_json = '{}', summary = '' WHERE id = NEW.id; END`)
}

// sendOnlyKeys is every device_id value the slot's rows can be stored under:
// its id, its number now, and the former ones no other slot holds. A number
// that another account's slot holds too is ErrNumberInUse.
func sendOnlyKeys(tx *sql.Tx, deviceID string, scope domainChatStorage.SendOnlyScope) (keys []string, jid string, err error) {
	if strings.TrimSpace(deviceID) == "" {
		return nil, "", fmt.Errorf("device id is required")
	}
	var adJID string
	if err := tx.QueryRow(`SELECT COALESCE(jid, ''), COALESCE(ad_jid, '') FROM devices WHERE device_id = ?`, deviceID).Scan(&jid, &adJID); err != nil {
		return nil, "", err
	}
	if jid != "" && len(scope.OthersSlots) > 0 {
		rows, err := tx.Query(`SELECT device_id FROM devices WHERE jid = ?`, jid)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, "", err
			}
			if slices.Contains(scope.OthersSlots, id) {
				return nil, "", domainChatStorage.ErrNumberInUse
			}
		}
		if err := rows.Err(); err != nil {
			return nil, "", err
		}
	}
	keys = []string{deviceID}
	for _, k := range []string{jid, adJID} {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	for _, k := range scope.FormerKeys {
		if k == "" || k == jid || k == adJID {
			continue
		}
		var taken int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM devices WHERE device_id <> ? AND ? IN (device_id, jid, ad_jid)`, deviceID, k).Scan(&taken); err != nil {
			return nil, "", err
		}
		if taken == 0 {
			keys = append(keys, k)
		}
	}
	return keys, jid, nil
}

func (r *SQLiteRepository) SetDeviceSendOnly(deviceID string, on bool, scope domainChatStorage.SendOnlyScope) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// The write comes first so the transaction waits its turn (busy_timeout)
	// while messages are arriving. A read first would fail with "database is
	// locked" as soon as anyone else wrote in between.
	result, err := tx.Exec(`UPDATE devices SET send_only = ?, updated_at = ? WHERE device_id = ?`, on, time.Now(), deviceID)
	if err != nil {
		return fmt.Errorf("failed to save send only: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	keys, jid, err := sendOnlyKeys(tx, deviceID, scope)
	if err != nil {
		return err
	}
	if jid != "" {
		if _, err := tx.Exec(`UPDATE devices SET send_only = ? WHERE jid = ?`, on, jid); err != nil {
			return fmt.Errorf("failed to save send only: %w", err)
		}
	}
	if on {
		for _, key := range keys {
			for _, table := range sendOnlyTables {
				if _, err := tx.Exec(`DELETE FROM `+table+` WHERE device_id = ?`, key); err != nil {
					return fmt.Errorf("failed to clear %s: %w", table, err)
				}
			}
			if _, err := tx.Exec(`UPDATE scheduled_sends SET payload_json = '{}', summary = ''
				WHERE device_id = ? AND status IN `+finishedScheduleStatuses, key); err != nil {
				return fmt.Errorf("failed to clear finished scheduled sends: %w", err)
			}
		}
	}
	return tx.Commit()
}

func (r *SQLiteRepository) DeviceSendOnly(keys ...string) (on, found bool, err error) {
	var marks []string
	var args []any
	for _, k := range keys {
		if k != "" {
			marks, args = append(marks, "?"), append(args, k)
		}
	}
	if len(args) == 0 {
		return false, false, nil
	}
	in := "(" + strings.Join(marks, ",") + ")"
	args = append(append(append([]any{}, args...), args...), args...)
	var total, sendOnly int
	err = r.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN send_only = 1 THEN 1 ELSE 0 END), 0) FROM devices
		WHERE device_id IN `+in+` OR jid IN `+in+` OR ad_jid IN `+in, args...).Scan(&total, &sendOnly)
	return sendOnly > 0, total > 0, err
}

func (r *SQLiteRepository) CountDeviceContent(deviceID string, scope domainChatStorage.SendOnlyScope) (int64, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	keys, _, err := sendOnlyKeys(tx, deviceID, scope)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, key := range keys {
		for _, table := range sendOnlyTables {
			var n int64
			if err := tx.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE device_id = ?`, key).Scan(&n); err != nil {
				return 0, err
			}
			total += n
		}
	}
	return total, nil
}
