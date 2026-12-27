package whatsapp

import (
	"fmt"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
)

// WTF: a slot whose row in devices cannot be read is held back: it is not
// loaded, and it does not stop the others from loading. It is not gone either.
// Its session and its name stay taken, and whoever asks for it is told to come
// back, until the row is repaired.

// heldBack is the unreadable row that id, a slot id or a JID, belongs to.
func (m *DeviceManager) heldBack(id string) *domainChatStorage.DeviceRecord {
	if id == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.heldBackLocked(id)
}

func (m *DeviceManager) heldBackLocked(id string) *domainChatStorage.DeviceRecord {
	for _, rec := range m.unread {
		if id != "" && (rec.DeviceID == id || rec.JID == id || rec.ADJID == id) {
			return rec
		}
	}
	return nil
}

// Unread says that slot id may well exist though it is not here: its row could
// not be read, or none could be.
func (m *DeviceManager) Unread(id string) bool {
	return m != nil && (m.NotReady() || m.heldBack(id) != nil)
}

// UnreadDevices lists the slots that are held back, with what is known of them.
func (m *DeviceManager) UnreadDevices() []domainChatStorage.DeviceRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]domainChatStorage.DeviceRecord, 0, len(m.unread))
	for _, rec := range m.unread {
		out = append(out, *rec)
	}
	return out
}

// missing is the error for a slot that is not loaded.
func (m *DeviceManager) missing(id string) error {
	if m.Unread(id) {
		return pkgError.ErrDevicesLoading
	}
	return fmt.Errorf("device %s not found", id)
}
