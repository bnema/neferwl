package ports

import (
	"sync/atomic"

	"github.com/bnema/neferwl/internal/domain"
)

// UserInputMailbox coalesces input per source without blocking its producer.
// Use NewUserInputMailbox and consume it from a single goroutine.
type UserInputMailbox struct {
	pending atomic.Uint32
	wake    chan struct{}
}

func NewUserInputMailbox() *UserInputMailbox {
	return &UserInputMailbox{wake: make(chan struct{}, 1)}
}

// Offer records sources before notifying; an already queued wake suffices.
func (m *UserInputMailbox) Offer(input domain.UserInput) {
	m.pending.Or(uint32(input))
	m.notify()
}

func (m *UserInputMailbox) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Wake must be received before Take. A nil mailbox never wakes.
func (m *UserInputMailbox) Wake() <-chan struct{} {
	if m == nil {
		return nil
	}
	return m.wake
}

// Take drains the pending sources. It may return zero if a racing offer
// was included in the previous drain but also queued another wake.
func (m *UserInputMailbox) Take() domain.UserInput {
	return domain.UserInput(m.pending.Swap(0))
}
