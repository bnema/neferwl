package drm

import (
	"testing"
	"time"
)

// BenchmarkCursorVRRScheduling measures the decision used by commitState to
// hold a cursor move for the next game frame or let it commit on its own.
func BenchmarkCursorVRRScheduling(b *testing.B) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		age  time.Duration
		wait bool
	}{
		{name: "recent-frame", age: cursorMinInterval / 2, wait: true},
		{name: "no-recent-frame", age: 2 * cursorMinInterval, wait: false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			o := Output{vrrOn: true, vrrGame: true, lastFrame: now.Add(-tc.age)}
			b.ReportAllocs()
			var wait bool
			for b.Loop() {
				wait = o.cursorWaits(now)
			}
			if wait != tc.wait {
				b.Fatalf("cursorWaits = %t, want %t", wait, tc.wait)
			}
		})
	}
}
