package wayland

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/purego-libwayland/server"
	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/domain"
)

func TestSurfaceAcquireStallAndStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		srv := &Server{log: zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &out}).WithField("component", "wayland"), syncWait: &syncWaiter{}, fifoSurfaces: map[*surface]struct{}{}, lastFlip: map[string]time.Time{}}
		surf := &surface{server: srv, x11win: &window{id: 42, mapped: true}, commitsReceived: 2, commitsApplied: 1, releasePointsSignalled: 3, releasePointsDropped: 4, releasePointsDeferred: 5}
		srv.surfaces = map[*server.Resource]*surface{nil: surf}
		u := &update{owner: surf, enqueued: time.Now(), pendingCommit: pendingCommit{sync: &commitSync{wait: &syncWait{explicit: true}, acquire: syncPoint{tl: &timeline{handle: 7, alive: true, uses: 1}, point: 11}}}}
		surf.queue = []*update{u}
		srv.fifoSurfaces[surf] = struct{}{}
		srv.tickFifo(time.Now(), nil)
		if u.blocked != blockAcquire {
			t.Fatalf("block = %v", u.blocked)
		}
		time.Sleep(501 * time.Millisecond)
		synctest.Wait()
		srv.tickFifo(time.Now(), nil)
		srv.tickFifo(time.Now(), nil)
		if n := bytes.Count(out.Bytes(), []byte("surface commit stalled")); n != 1 {
			t.Fatalf("warnings=%d: %s", n, out.String())
		}
		time.Sleep(10*time.Second - 501*time.Millisecond)
		synctest.Wait()
		srv.reportSurfaceStats(time.Now())
		dec := json.NewDecoder(&out)
		var warning, stats map[string]any
		if err := dec.Decode(&warning); err != nil {
			t.Fatal(err)
		}
		if err := dec.Decode(&stats); err != nil {
			t.Fatal(err)
		}
		for k, want := range map[string]any{"message": "surface stats", "component": "wayland", "window": float64(42), "head_block": "acquire", "head_age_ms": float64(10000), "queue_len": float64(1), "commits_received": float64(2), "commits_applied": float64(1), "release_points_signalled": float64(3), "release_points_dropped": float64(4), "release_points_deferred": float64(5), "sub": false, "surface": float64(0)} {
			if stats[k] != want {
				t.Errorf("%s=%v, want %v", k, stats[k], want)
			}
		}
		if warning["acquire_point"] != float64(11) || warning["acquire_timeline"] != float64(7) || warning["release_points_deferred"] != float64(5) || warning["sub"] != false {
			t.Fatalf("warning: %v", warning)
		}
		srv.reportSurfaceStats(time.Now())
		var next map[string]any
		if err := json.NewDecoder(&out).Decode(&next); err != nil {
			t.Fatal(err)
		}
		if next["commits_received"] != float64(0) || next["release_points_dropped"] != float64(0) || next["release_points_deferred"] != float64(0) {
			t.Fatalf("not interval counts: %v", next)
		}
		// Retire the warned head through the production queue teardown, then
		// capture a new commit. Pool reuse is deliberately not assumed.
		u.sync.release = syncPoint{tl: &timeline{alive: true, uses: 1}, point: 13}
		surf.dropQueue()
		surf.queueUpdateAt(time.Now())
		fresh := surf.queue[0]
		fresh.sync = &commitSync{release: syncPoint{tl: &timeline{alive: true, uses: 1}, point: 14}, wait: &syncWait{explicit: true}, acquire: syncPoint{tl: &timeline{handle: 7, alive: true, uses: 1}, point: 12}}
		if !fresh.enqueued.Equal(time.Now()) {
			t.Fatal("new head age not reset")
		}
		out.Reset()
		srv.tickFifo(time.Now(), nil)
		time.Sleep(501 * time.Millisecond)
		synctest.Wait()
		srv.tickFifo(time.Now(), nil)
		srv.tickFifo(time.Now(), nil)
		var rearmed map[string]any
		if err := json.Unmarshal(out.Bytes(), &rearmed); err != nil {
			t.Fatal(err)
		}
		if rearmed["message"] != "surface commit stalled" || rearmed["head_age_ms"] != float64(501) {
			t.Fatalf("fresh head warning: %v", rearmed)
		}
		surf.dropQueue()
		srv.drainDeferredReleases(true)
		srv.reportSurfaceStats(time.Now()) // consume release/drop activity
		out.Reset()
		srv.reportSurfaceStats(time.Now())
		if out.Len() != 0 {
			t.Fatalf("idle surface logged: %s", out.String())
		}
	})
}

// A stall on an acquire nobody can see (output off, or window suspended)
// is logged at debug: the client may throttle its GPU work then. The same
// head warns once a display shows it. Override-redirect windows, drawn on
// every output they cross, and other blocks always warn.
func TestSurfaceStallUnseenIsDebug(t *testing.T) {
	for _, tc := range []struct {
		name      string
		off       bool
		visible   bool
		override  bool
		timestamp bool
		unseen    []string // stall levels while unseen
		shown     []string // stall levels once shown
	}{
		{name: "seen", visible: true, unseen: []string{"warn"}},
		{name: "output off", off: true, visible: true, unseen: []string{"debug"}, shown: []string{"warn"}},
		{name: "suspended", visible: false, unseen: []string{"debug"}, shown: []string{"warn"}},
		{name: "override across outputs", off: true, override: true, unseen: []string{"warn"}},
		{name: "timestamp while off", off: true, visible: true, timestamp: true, unseen: []string{"warn"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				srv := &Server{log: zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &out}).WithField("component", "wayland"), syncWait: &syncWaiter{}, fifoSurfaces: map[*surface]struct{}{}, lastFlip: map[string]time.Time{}, outputsOff: map[string]bool{"DP-1": tc.off}}
				win := &window{id: 42, mapped: true, hasLast: true}
				win.last.Output = "DP-1"
				if tc.visible {
					win.last.Demand = domain.RenderDisplayed
				}
				if tc.override {
					// Its origin is on DP-1, which is off; it also crosses DP-2.
					win.x11 = &x11Window{override: true, rect: domain.Rect{X: 4, Y: 0, W: 8, H: 8}}
					srv.outputPlaces = domain.Layout{
						{Info: domain.OutputInfo{Name: "DP-1"}, Width: 8, Height: 8, Scale: 1},
						{Info: domain.OutputInfo{Name: "DP-2"}, X: 8, Width: 8, Height: 8, Scale: 1},
					}
				}
				surf := &surface{server: srv, x11win: win}
				srv.surfaces = map[*server.Resource]*surface{nil: surf}
				u := &update{owner: surf, enqueued: time.Now(), pendingCommit: pendingCommit{sync: &commitSync{wait: &syncWait{explicit: true}, acquire: syncPoint{tl: &timeline{handle: 7, alive: true, uses: 1}, point: 11}}}}
				if tc.timestamp {
					u.sync, u.at = nil, time.Now().Add(time.Second)
				}
				surf.queue = []*update{u}
				srv.fifoSurfaces[surf] = struct{}{}
				srv.tickFifo(time.Now(), nil)
				time.Sleep(501 * time.Millisecond)
				synctest.Wait()
				srv.tickFifo(time.Now(), nil)
				srv.tickFifo(time.Now(), nil)
				if got := stallLevels(t, &out); !slices.Equal(got, tc.unseen) {
					t.Fatalf("unseen stall levels %v, want %v", got, tc.unseen)
				}
				out.Reset()
				// Shown again: power on and make visible.
				srv.outputsOff = map[string]bool{}
				win.last.Demand = domain.RenderDisplayed
				srv.tickFifo(time.Now(), nil)
				srv.tickFifo(time.Now(), nil)
				if got := stallLevels(t, &out); !slices.Equal(got, tc.shown) {
					t.Fatalf("shown stall levels %v, want %v", got, tc.shown)
				}
			})
		})
	}
}

// stallLevels returns the levels of the stall entries in out.
func stallLevels(t *testing.T, out *bytes.Buffer) []string {
	t.Helper()
	var got []string
	for line := range strings.Lines(out.String()) {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		if e["message"] == "surface commit stalled" {
			got = append(got, e["level"].(string))
		}
	}
	return got
}

func TestSurfaceBarrierWaitDoesNotWarn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		srv := &Server{log: zerowrap.New(zerowrap.Config{Output: &out}).WithField("component", "wayland")}
		surf := &surface{server: srv, x11win: &window{id: 42, mapped: true}, barrier: true}
		u := &update{owner: surf, enqueued: time.Now(), pendingCommit: pendingCommit{wait: true}}
		surf.queue = []*update{u}
		if u.graphReady(time.Now()) || u.blocked != blockBarrier {
			t.Fatal("expected barrier wait")
		}
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		surf.reportStall(time.Now())
		// Even an intentionally suspended FIFO barrier is not a stall warning.
		time.Sleep(time.Second)
		synctest.Wait()
		surf.reportStall(time.Now())
		if out.Len() != 0 {
			t.Fatalf("barrier warned: %s", out.String())
		}
	})
}

func TestSurfaceReleaseSignalCount(t *testing.T) {
	dev := newMocksyncobjDevice(t)
	dev.EXPECT().signal(uint32(7), uint64(11)).Return(nil).Once()
	srv := &Server{}
	surf := &surface{server: srv}
	srv.releaseSync(syncHold{owner: surf, release: syncPoint{tl: &timeline{dev: dev, handle: 7, alive: true, uses: 1}, point: 11}})
	if surf.releasePointsSignalled != 1 {
		t.Fatal("successful signal not counted")
	}
}

func TestSubsurfaceStatsAndStallAttribution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		srv := &Server{log: zerowrap.New(zerowrap.Config{Format: "json", Output: &out}).WithField("component", "wayland")}
		root := &surface{server: srv, x11win: &window{id: 42, mapped: true}}
		child := &surface{server: srv, commitsReceived: 1, releasePointsDeferred: 2}
		child.sub.parent = root
		child.queue = []*update{{enqueued: time.Now(), blocked: blockAcquire}}
		srv.surfaces = map[*server.Resource]*surface{nil: child}
		time.Sleep(time.Second)
		synctest.Wait()
		srv.reportSurfaceStats(time.Now())
		dec := json.NewDecoder(&out)
		for _, message := range []string{"surface commit stalled", "surface stats"} {
			var event map[string]any
			if err := dec.Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event["message"] != message || event["window"] != float64(42) || event["sub"] != true || event["release_points_deferred"] != float64(2) {
				t.Fatalf("attribution: %v", event)
			}
		}
		child.queue = nil
		out.Reset()
		child.releasePointsDeferred++
		srv.reportSurfaceStats(time.Now())
		var event map[string]any
		if err := json.Unmarshal(out.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event["release_points_deferred"] != float64(1) {
			t.Fatalf("deferred-only interval: %v", event)
		}
	})
}
