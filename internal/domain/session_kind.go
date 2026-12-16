package domain

// SessionKind says how a control session is owned and how long it lives.
type SessionKind uint8

const (
	// KindEphemeral is a headless session that ends with its TTL or owner.
	KindEphemeral SessionKind = iota
	// KindPersistent is a headless session that is kept until removed.
	KindPersistent
	// KindDesktop is the live DRM desktop session.
	KindDesktop
)

// DesktopSessionID is the session id of the DRM desktop.
const DesktopSessionID = "desktop"

// String returns the name of the kind as stored in session metadata.
func (k SessionKind) String() string {
	switch k {
	case KindEphemeral:
		return "ephemeral"
	case KindPersistent:
		return "persistent"
	case KindDesktop:
		return "desktop"
	default:
		return "unknown"
	}
}
