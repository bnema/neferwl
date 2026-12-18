package ports

import "github.com/bnema/neferwl/internal/domain"

// Peer identifies a client process by plain values; the adapter that accepts
// the connection resolves them from the kernel.
type Peer struct {
	PID int
	// Exe is the absolute path of the peer's executable; empty when ExeErr is set.
	Exe string
	// ExeErr is why Exe could not be resolved; nil when it was.
	ExeErr error
	// Dev and Ino identify the file the peer runs (stat of its /proc exe
	// link), which Exe, a path inside the peer's mount namespace, does not.
	// Zero when unknown.
	Dev, Ino uint64
}

// Permissions decides which caps an identified peer executable holds. It
// gates both the desktop control socket and Wayland protocols. An unknown or
// unidentified peer holds none.
type Permissions interface {
	Caps(peer Peer) domain.Caps
}

func (Peer) peer() {}

// Peer implements its seal so the method counts as used.
var _ interface{ peer() } = Peer{}
