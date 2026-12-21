package wayland

import (
	"context"

	"github.com/bnema/neferwl/internal/ports"
)

// forwardInbound serves the low-rate channels on one goroutine: what backends
// and adapters report is applied on the display goroutine, and queued lease
// requests go out in order. A closed channel stops only its own forwarding;
// a nil one is never ready.
func (s *Server) forwardInbound(ctx context.Context) {
	ch := s.channels
	// Messages own their fds: close those still queued when the display stops.
	defer s.closeQueuedLeaseEvents()
	for {
		// The send case stays disabled while nothing is queued, and never
		// stops the receive cases: the backend may wait on one of them.
		var requests chan<- ports.LeaseMessage
		request := s.nextLeaseRequest()
		if request != nil {
			requests = ch.LeaseRequests
		}
		var apply func()
		var lease ports.LeaseMessage
		select {
		case <-ctx.Done():
			return
		case <-s.display.Stopped():
			return
		case <-s.leaseReady:
			continue
		case requests <- request:
			s.popLeaseRequest()
			continue
		case event, ok := <-ch.SecurityEvents:
			if !ok {
				ch.SecurityEvents = nil
				continue
			}
			apply = func() { s.applySecurityEvent(event) }
		case event, ok := <-ch.LeaseEvents:
			if !ok {
				ch.LeaseEvents = nil
				continue
			}
			lease, apply = event, func() { s.applyLeaseEvent(event) }
		case snapshot, ok := <-ch.Workspaces:
			if !ok {
				ch.Workspaces = nil
				continue
			}
			apply = func() { s.updateWorkspaces(snapshot) }
		case formats, ok := <-ch.OutputFormats:
			if !ok {
				ch.OutputFormats = nil
				continue
			}
			apply = func() { s.applyOutputFormats(formats) }
		case heads, ok := <-ch.OutputHeads:
			if !ok {
				ch.OutputHeads = nil
				continue
			}
			apply = func() { s.setOutputHeads(heads) }
		case result, ok := <-ch.OutputApplied:
			if !ok {
				ch.OutputApplied = nil
				continue
			}
			apply = func() { s.applyOutputResult(result) }
		case on, ok := <-ch.IdleInhibited:
			if !ok {
				ch.IdleInhibited = nil
				continue
			}
			apply = func() { s.setBusInhibited(on) }
		case _, ok := <-ch.IdleActivity:
			if !ok {
				ch.IdleActivity = nil
				continue
			}
			apply = s.userActivity
		}
		if !s.display.Do(apply) {
			if lease != nil {
				s.closeLeaseFiles(lease)
			}
			return
		}
	}
}
