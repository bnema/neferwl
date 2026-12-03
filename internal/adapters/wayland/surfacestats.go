package wayland

import (
	"time"

	"github.com/rs/zerolog"
)

// headBlock is recorded with the cached readiness result, without formatting
// strings or allocating on the commit path.
type headBlock uint8

const (
	blockNone headBlock = iota
	blockBarrier
	blockTimestamp
	blockAcquire
	blockImplicit
	blockSynced
	blockPrev
	blockDeps
)

func (b headBlock) String() string {
	switch b {
	case blockBarrier:
		return "barrier"
	case blockTimestamp:
		return "timestamp"
	case blockAcquire:
		return "acquire"
	case blockImplicit:
		return "implicit"
	case blockSynced:
		return "synced"
	case blockPrev:
		return "prev"
	case blockDeps:
		return "deps"
	default:
		return "none"
	}
}

func (s *surface) headState(now time.Time) (time.Duration, headBlock) {
	if len(s.queue) == 0 {
		return 0, blockNone
	}
	u := s.queue[0]
	if u.synced {
		return max(now.Sub(u.enqueued), 0), blockSynced
	}
	return max(now.Sub(u.enqueued), 0), u.blocked
}

// stallReport is the strongest stall report sent for a queue head.
type stallReport uint8

const (
	stallNone stallReport = iota
	stallDebug
	stallWarn
)

// logSurfaceState runs only on the display goroutine. Stall messages leave the
// interval baselines untouched so the next stats line still covers all activity.
// A stall is logged at level; stats lines are info.
func (s *surface) logSurfaceState(now time.Time, stall stallReport) {
	age, block := s.headState(now)
	level := zerolog.InfoLevel
	switch stall {
	case stallWarn:
		level = zerolog.WarnLevel
	case stallDebug:
		level = zerolog.DebugLevel
	}
	e := s.server.log.WithLevel(level)
	e = e.Uint64("window", uint64(s.root().windowID())).
		Bool("sub", s.sub.parent != nil).
		Uint32("surface", s.surfaceID()).
		Uint64("commits_received", s.commitsReceived-s.statsReceived).
		Uint64("commits_applied", s.commitsApplied-s.statsApplied).
		Int("queue_len", len(s.queue)).
		Int64("head_age_ms", age.Milliseconds()).
		Str("head_block", block.String()).
		Uint64("release_points_signalled", s.releasePointsSignalled-s.statsSignalled).
		Uint64("release_points_dropped", s.releasePointsDropped-s.statsDropped).
		Uint64("release_points_deferred", s.releasePointsDeferred-s.statsDeferred)
	if stall != stallNone {
		if block == blockAcquire {
			cs := s.queue[0].sync
			if cs != nil && cs.acquire.set() {
				e = e.Uint64("acquire_point", cs.acquire.point).Uint32("acquire_timeline", cs.acquire.tl.handle)
			}
		}
		e.Msg("surface commit stalled")
		return
	}
	e.Msg("surface stats")
}

// unseen reports that no powered-on display shows surf: its window is
// suspended, or the output it is paced on is turned off. Override-redirect
// X11 windows are paced on the output of their origin but drawn on every
// output they cross, so they are never unseen.
func (s *Server) unseen(surf *surface) bool {
	if w := toplevelRoot(surf).x11win; w != nil && w.isOverride() {
		return false
	}
	name := s.frameOutput(surf)
	return name == suspendedFrameQueue || (name != "" && s.outputsOff[name])
}

func (s *surface) reportStall(now time.Time) {
	if s.root().windowID() == 0 || len(s.queue) == 0 {
		return
	}
	u := s.queue[0]
	age, block := s.headState(now)
	// FIFO barriers intentionally wait for refresh and are not evidence of a
	// wedged acquire. A later non-barrier block can still warn for this head.
	if u.stall == stallWarn || age <= 500*time.Millisecond || block == blockBarrier || block == blockNone {
		return
	}
	// A client nobody sees may throttle its GPU work: a slow acquire is
	// expected then and logs at debug. The same head still warns once
	// a display shows it.
	stall := stallWarn
	if block == blockAcquire && s.server.unseen(s) {
		stall = stallDebug
	}
	if stall <= u.stall {
		return
	}
	u.stall = stall
	s.logSurfaceState(now, stall)
}

// reportSurfaceStats is posted by the existing ten-second command stats timer.
// It does not evaluate readiness (which can cancel waits), apply, or wake work.
func (s *Server) reportSurfaceStats(now time.Time) {
	for _, surf := range s.surfaces {
		if surf.root().windowID() != 0 && (surf.commitsReceived != surf.statsReceived || surf.commitsApplied != surf.statsApplied ||
			surf.releasePointsSignalled != surf.statsSignalled || surf.releasePointsDropped != surf.statsDropped ||
			surf.releasePointsDeferred != surf.statsDeferred || len(surf.queue) != 0) {
			surf.reportStall(now)
			surf.logSurfaceState(now, stallNone)
		}
		surf.statsDeferred = surf.releasePointsDeferred
		surf.statsReceived, surf.statsApplied = surf.commitsReceived, surf.commitsApplied
		surf.statsSignalled, surf.statsDropped = surf.releasePointsSignalled, surf.releasePointsDropped
	}
}

// surfaceID also supports diagnostic-only surfaces without a protocol resource.
func (s *surface) surfaceID() uint32 {
	if s.wl == nil {
		return 0
	}
	return s.wl.ID()
}
