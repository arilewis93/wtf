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
	out = append(out, `CREATE TRIGGER IF NOT EXISTS send_only_scheduled_sends AFTER UPDATE OF status ON scheduled_sends
		WHEN NEW.status IN `+finishedScheduleStatuses+`
			AND EXISTS (SELECT 1 FROM devices d WHERE d.send_only = 1 AND NEW.device_id IN (d.device_id, d.jid, d.ad_jid))
		BEGIN UPDATE scheduled_sends SET payload_json = '{}', summary = '' WHERE id = NEW.id; END`)
	return append(out, `CREATE TABLE IF NOT EXISTS send_only_sent_ids (
		device_id TEXT NOT NULL, message_id TEXT NOT NULL, sent_at INTEGER NOT NULL,
		PRIMARY KEY (device_id, message_id))`)
}

// sentIDsKept is how long a sent message's id is remembered: a little longer
// than WhatsApp lets anybody delete a message for everyone.
const sentIDsKept = 72 * time.Hour

func (r *SQLiteRepository) RecordSentID(deviceID, messageID string) error {
	if deviceID == "" || messageID == "" {
		return fmt.Errorf("device id and message id are required")
	}
	if _, err := r.db.Exec(`INSERT OR REPLACE INTO send_only_sent_ids (device_id, message_id, sent_at) VALUES (?, ?, ?)`,
		deviceID, messageID, time.Now().Unix()); err != nil {
		return err
	}
	return r.purgeSentIDs()
}

func (r *SQLiteRepository) purgeSentIDs() error {
	_, err := r.db.Exec(`DELETE FROM send_only_sent_ids WHERE sent_at < ?`, time.Now().Add(-sentIDsKept).Unix())
	return err
}

func (r *SQLiteRepository) MessageWasSent(messageID string, keys ...string) (bool, error) {
	marks, args := inKeys(keys)
	if len(args) == 0 || messageID == "" {
		return false, nil
	}
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM send_only_sent_ids WHERE message_id = ? AND device_id IN `+marks,
		append([]any{messageID}, args...)...).Scan(&n)
	return n > 0, err
}

// inKeys is the "(?,?)" and its values for the keys that are not empty.
func inKeys(keys []string) (marks string, args []any) {
	var m []string
	for _, k := range keys {
		if k != "" {
			m, args = append(m, "?"), append(args, k)
		}
	}
	return "(" + strings.Join(m, ",") + ")", args
}

// sendOnlyKeys is every device_id value the slot's rows can be stored under:
// its id and those of the account's other slots for the number, the number, and
// the former ones no other slot holds. A number that another account's slot
// holds too is ErrNumberInUse.
func sendOnlyKeys(tx *sql.Tx, deviceID string, scope domainChatStorage.SendOnlyScope) (keys []string, jid string, err error) {
	if strings.TrimSpace(deviceID) == "" {
		return nil, "", fmt.Errorf("device id is required")
	}
	var adJID string
	if err := tx.QueryRow(`SELECT COALESCE(jid, ''), COALESCE(ad_jid, '') FROM devices WHERE device_id = ?`, deviceID).Scan(&jid, &adJID); err != nil {
		return nil, "", err
	}
	add := func(k string) {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	add(deviceID)
	for _, id := range scope.SignedOutSlots {
		add(id)
	}
	if jid != "" {
		rows, err := tx.Query(`SELECT device_id, COALESCE(ad_jid, '') FROM devices WHERE jid = ?`, jid)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		for rows.Next() {
			var id, ad string
			if err := rows.Scan(&id, &ad); err != nil {
				return nil, "", err
			}
			if slices.Contains(scope.OthersSlots, id) {
				return nil, "", domainChatStorage.ErrNumberInUse
			}
			add(id)
			if ad != jid { // the number itself is for below
				add(ad)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, "", err
		}
	}
	if scope.NumberShared {
		return keys, jid, nil
	}
	add(jid)
	add(adJID)
	for _, k := range scope.FormerKeys {
		if k == "" || k == jid || k == adJID {
			continue
		}
		var taken int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM devices WHERE device_id <> ? AND ? IN (device_id, jid, ad_jid)`, deviceID, k).Scan(&taken); err != nil {
			return nil, "", err
		}
		if taken == 0 {
			add(k)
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
	for _, id := range scope.SignedOutSlots {
		if _, err := tx.Exec(`UPDATE devices SET send_only = ? WHERE device_id = ? AND COALESCE(jid, '') = ''`, on, id); err != nil {
			return fmt.Errorf("failed to save send only: %w", err)
		}
	}
	if on {
		now := time.Now()
		for _, key := range keys {
			// What the number sent these last days it can still delete.
			if _, err := tx.Exec(`INSERT OR IGNORE INTO send_only_sent_ids (device_id, message_id, sent_at)
				SELECT device_id, id, ? FROM messages WHERE device_id = ? AND is_from_me = 1 AND timestamp > ?`,
				now.Unix(), key, now.Add(-sentIDsKept).UTC()); err != nil {
				return fmt.Errorf("failed to keep sent ids: %w", err)
			}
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
	in, args := inKeys(keys)
	if len(args) == 0 {
		return false, false, nil
	}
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
