package ports

import "github.com/bnema/neferwl/internal/domain"

// ControlPeer identifies a control client by plain values; the adapter that
// accepts the connection resolves them from the kernel.
type ControlPeer struct {
	PID int
	// Exe is the absolute path of the peer's executable; empty when ExeErr is set.
	Exe string
	// ExeErr is why Exe could not be resolved; nil when it was.
	ExeErr error
}

// ControlGrants decides which control caps a peer holds. An unknown or
// unidentified peer holds none.
type ControlGrants interface {
	Caps(peer ControlPeer) domain.Caps
}

func (ControlPeer) controlPeer() {}

// ControlPeer implements its seal so the method counts as used.
var _ interface{ controlPeer() } = ControlPeer{}
