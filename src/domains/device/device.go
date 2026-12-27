package device

import "time"

// DeviceState represents the connection lifecycle of a WhatsApp device.
// States are intentionally string-based for easy logging and JSON responses.
type DeviceState string

const (
	DeviceStateDisconnected DeviceState = "disconnected"
	DeviceStateConnecting   DeviceState = "connecting"
	DeviceStateConnected    DeviceState = "connected"
	DeviceStateLoggedIn     DeviceState = "logged_in"
)

// Device describes a WhatsApp account/device tracked by the system.
type Device struct {
	ID          string      `json:"id"`
	PhoneNumber string      `json:"phone_number,omitempty"`
	DisplayName string      `json:"display_name,omitempty"`
	State       DeviceState `json:"state"`
	JID         string      `json:"jid,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	// WTF: the owner's own name for the number (multi-user only; empty upstream).
	Label string `json:"label,omitempty"`
	// WTF: the number sends but nothing it says or receives is stored or
	// forwarded. Always present, so a client can tell "off" from an older server.
	SendOnly bool `json:"send_only"`
	// WTF: whether the number in this slot may be used. Wait for LinkLinked
	// after a scan: a phone is "logged_in" a moment before its link is checked.
	Link LinkState `json:"link"`
	// WTF: why the last link was refused, and when, while Link is LinkRefused.
	LinkRefusal   string     `json:"link_refusal,omitempty"`
	LinkRefusedAt *time.Time `json:"link_refused_at,omitempty"`
}

// LinkState is where a slot is between an unused QR code and a usable number (WTF).
type LinkState string

const (
	LinkUnlinked LinkState = "unlinked" // no phone has scanned it
	LinkChecking LinkState = "checking" // scanned; it may still be refused
	LinkLinked   LinkState = "linked"   // accepted
	LinkRefused  LinkState = "refused"  // see LinkRefusal; it is being logged out, or is out
)
