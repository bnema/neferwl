package app

import (
	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/core"
)

// coreStatsReport logs core's command counters; the wayland server runs it
// with its own periodic stats. A queued command or a flush wait means the
// display goroutine held core's commands up; a period with no counter set logs
// nothing (a wait that ends after the report still logs, with no new command).
func coreStatsReport(c *core.Core, log zerowrap.Logger) func() {
	return func() {
		s := c.CommandStats()
		if s == (core.CommandStats{}) {
			return
		}
		log.Info().Int("direct", s.Direct).Int("queued", s.Queued).Int("merged", s.Merged).
			Uint64("max_backlog", s.MaxBacklog).
			Float64("max_queue_wait_ms", s.MaxQueueWait.Seconds()*1e3).
			Float64("max_flush_wait_ms", s.MaxFlushWait.Seconds()*1e3).Msg("outbox stats")
	}
}
