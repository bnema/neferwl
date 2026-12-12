package surfaces

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRouteGate(t *testing.T) {
	t0 := time.Unix(100, 0)
	var g RouteGate
	_, wait := g.Wait(t0)
	require.False(t, wait, "zero gate never waits")
	g.Scene(0, t0)
	_, wait = g.Wait(t0)
	require.False(t, wait, "Routes=0 never gates")

	g.Scene(2, t0)
	d, wait := g.Wait(t0)
	require.True(t, wait)
	require.Equal(t, routeWait, d)
	g.Scene(2, t0.Add(40*time.Millisecond)) // the same need keeps the deadline
	d, wait = g.Wait(t0.Add(40 * time.Millisecond))
	require.True(t, wait)
	require.Equal(t, 60*time.Millisecond, d)
	g.Batch(1)
	_, wait = g.Wait(t0)
	require.True(t, wait, "older generation does not release")
	g.Batch(2)
	_, wait = g.Wait(t0)
	require.False(t, wait)
	require.False(t, g.Late(t0.Add(time.Hour)))

	g.Scene(3, t0)
	_, wait = g.Wait(t0.Add(routeWait))
	require.False(t, wait, "renders after routeWait")
	require.False(t, g.Late(t0.Add(routeWait-1)))
	require.True(t, g.Late(t0.Add(routeWait)))
	require.False(t, g.Late(t0.Add(routeWait)), "one report per expiry")
	g.Scene(3, t0.Add(time.Second)) // the same need does not re-arm
	_, wait = g.Wait(t0.Add(time.Second))
	require.False(t, wait)
	g.Batch(3)
	g.Scene(2, t0) // an older need never gates
	_, wait = g.Wait(t0)
	require.False(t, wait)
}

func TestRouteGateProtectedBypass(t *testing.T) {
	now := time.Unix(100, 0)
	var g RouteGate
	g.Scene(1, now)
	d, wait := g.WaitForFrame(now, true, true, nil)
	require.False(t, wait)
	require.Zero(t, d)
	require.False(t, g.ShouldWarn(now), "bypass is not an expiry")

	d, wait = g.WaitForFrame(now.Add(40*time.Millisecond), true, false, nil)
	require.True(t, wait, "bypass leaves the pending generation intact")
	require.Equal(t, 60*time.Millisecond, d)
	require.True(t, g.ShouldWarn(now.Add(routeWait)), "a bypassed wait can still expire")
}

func TestRouteGateLiveProtectionIsLazy(t *testing.T) {
	now := time.Unix(100, 0)
	var g RouteGate
	checks := 0
	protected := func() bool {
		checks++
		return true
	}

	_, wait := g.WaitForFrame(now, true, false, protected)
	require.False(t, wait, "no pending generation")
	g.Scene(1, now)
	_, wait = g.WaitForFrame(now, false, false, protected)
	require.False(t, wait, "no dirty accepted scene")
	_, wait = g.WaitForFrame(now, true, true, protected)
	require.False(t, wait, "scene is already protected")
	_, wait = g.WaitForFrame(now.Add(routeWait), true, false, protected)
	require.False(t, wait, "deadline already expired")
	require.Zero(t, checks)

	d, wait := g.WaitForFrame(now, true, false, protected)
	require.False(t, wait, "live protection bypasses the wait")
	require.Zero(t, d)
	require.Equal(t, 1, checks)
}

func TestRouteGateWarningThrottle(t *testing.T) {
	now := time.Unix(100, 0)
	var g RouteGate
	g.Scene(1, now)
	first := now.Add(routeWait)
	require.True(t, g.ShouldWarn(first))
	require.False(t, g.ShouldWarn(first), "one warning per expiry")

	boundary := first.Add(10 * time.Second)
	g.Scene(2, now.Add(time.Second))
	require.False(t, g.ShouldWarn(boundary.Add(-time.Nanosecond)), "still throttled")
	require.False(t, g.ShouldWarn(boundary), "a suppressed expiry is consumed")

	g.Scene(3, boundary.Add(-routeWait))
	require.True(t, g.ShouldWarn(boundary), "a fresh expiry can warn at exactly 10s")
	g.Scene(4, boundary)
	require.False(t, g.ShouldWarn(boundary.Add(routeWait)), "a warning restarts the throttle")
}

func TestRouteGateAllocations(t *testing.T) {
	var g RouteGate
	now := time.Unix(100, 0)
	gen := uint64(0)
	cycle := func() {
		gen++
		g.Scene(gen, now)
		g.Wait(now)
		g.Batch(gen)
		g.Wait(now)
		g.Late(now)
	}
	if allocs := testing.AllocsPerRun(100, cycle); allocs != 0 {
		t.Errorf("route gate cycle: %.1f allocs, want 0", allocs)
	}
}
