package supervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/adapters/drm"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/outputkit/cursors"
	"github.com/bnema/neferwl/internal/adapters/outputkit/routing"
	"github.com/bnema/neferwl/internal/adapters/outputkit/virtuals"
	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

// Card.Scan itself is covered with generated KMS mocks in package drm; its
// unexported KMS seam cannot be reached from here, so these tests drive the
// supervisor with the ScanResult values Scan reports.

// swapRun runs DP-1 on a card, plus a declared virtual "tv" that only a scan
// starts: an OutputAdded for tv proves that a scan ran.
type swapRun struct {
	run    *outputsRun
	card   *drmCard
	events chan ports.OutputEvent
}

func newSwapRun(t *testing.T, ctx context.Context, stopErr error) *swapRun {
	t.Helper()
	events := make(chan ports.OutputEvent, 16)
	ch := routing.Channels{Events: events}
	set := routing.NewSet(ctx, nil, ch.Routes())
	t.Cleanup(func() { _ = set.Wait() })
	log := logging.For(ctx, "drm")
	r := portsmocks.NewMockRenderer(t)
	r.EXPECT().Close().Return().Maybe()
	host := virtuals.New(set, ch, cursors.New(nil, 0), func(int, int) (ports.Renderer, error) { return r, nil }, log)
	apply := core.NewOutputApply(core.NewOutputOverrides(domain.Config{Outputs: []domain.OutputConfig{{Name: "tv", Virtual: true, Mode: "10x10"}}}, false))
	card := &drmCard{Card: &drm.Card{}}
	run := &outputsRun{ctx: ctx, b: &Backend{}, ch: ch, set: set, virtuals: host, apply: apply, log: log, appLog: log,
		curs: cursors.New(nil, 0), cards: map[string]*drmCard{"DP-1": card}, outputs: map[string]*drm.Output{},
		stopping: map[string]bool{}, rescan: map[string]bool{}, lastHeads: map[*drmCard][]domain.OutputHead{},
		progress: &core.ApplyProgress{}, readySources: map[string]domain.OutputInstance{}, stopReady: map[string]chan struct{}{}}
	if !set.Start(ctx, "DP-1", func(octx context.Context, _ routing.Feed) error { <-octx.Done(); return stopErr }) {
		t.Fatal("start")
	}
	return &swapRun{run: run, card: card, events: events}
}

// finish handles DP-1's stop and returns core's lifecycle events as
// "kind name", in order.
func (s *swapRun) finish(t *testing.T) []string {
	t.Helper()
	stopped := <-s.run.set.Stopped
	if err, exit := s.run.onStopped(stopped); err != nil || exit {
		t.Fatalf("onStopped: %v %v", err, exit)
	}
	synctest.Wait()
	var got []string
	for len(s.events) > 0 {
		switch ev := (<-s.events).(type) {
		case ports.OutputRemoved:
			got = append(got, "removed "+ev.Name)
		case ports.OutputAdded:
			got = append(got, "added "+ev.Info.Name)
		case ports.OutputHDRCaps:
			// Sent by the virtual's own owner goroutine: its position
			// relative to the supervisor's events is not ordered.
		default:
			got = append(got, fmt.Sprintf("%T", ev))
		}
	}
	if len(s.run.rescan)+len(s.run.stopping) != 0 {
		t.Fatalf("stop bookkeeping retained: %v %v", s.run.rescan, s.run.stopping)
	}
	return got
}

// Removal first, then one rescan: core never keeps DP-1's screen, and a
// connector that came back is reopened as a new output. Here the rescan
// starts the declared virtual tv; DP-1's card has no connector to scan, as
// after an unplug, so the rescan adds nothing for it.
var removedThenScanned = []string{"removed DP-1", "added tv"}

func TestScanStopRemovesThenRescans(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scans []drm.ScanResult
		err   error
		want  []string
	}{
		{"swap", []drm.ScanResult{{Swapped: []string{"DP-1"}}}, nil, removedThenScanned},
		{"unplug", []drm.ScanResult{{Removed: []string{"DP-1"}}}, nil, removedThenScanned},
		// The port flapped: by the next scan a monitor is back on it.
		{"pending removal then swap", []drm.ScanResult{{Removed: []string{"DP-1"}}, {Swapped: []string{"DP-1"}}}, nil, removedThenScanned},
		{"pending removal then restart", []drm.ScanResult{{Removed: []string{"DP-1"}}, {Replaced: []string{"DP-1"}}}, nil, removedThenScanned},
		{"pending removal then same monitor", []drm.ScanResult{{Removed: []string{"DP-1"}}, {}}, nil, removedThenScanned},
		// A restart scans once itself and is never rescanned again. With no
		// connector back, the screen is removed after that scan.
		{"restart", []drm.ScanResult{{Replaced: []string{"DP-1"}}}, nil, []string{"added tv", "removed DP-1"}},
		// A restart would keep the screen; the swap turns it into a removal.
		{"pending restart then swap", []drm.ScanResult{{Replaced: []string{"DP-1"}}, {Swapped: []string{"DP-1"}}}, nil, removedThenScanned},
		// A failed output is not reopened until the next hotplug.
		{"swap with error", []drm.ScanResult{{Swapped: []string{"DP-1"}}}, errors.New("renderer failed"), []string{"removed DP-1"}},
		{"unplug with error", []drm.ScanResult{{Removed: []string{"DP-1"}}}, errors.New("renderer failed"), []string{"removed DP-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s := newSwapRun(t, ctx, tc.err)
				for _, r := range tc.scans {
					s.run.stopScanned(s.card, r)
				}
				if got := s.finish(t); !slices.Equal(got, tc.want) {
					t.Fatalf("events %v, want %v", got, tc.want)
				}
			})
		})
	}
}

func TestForcedStopClearsRescan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := newSwapRun(t, ctx, nil)
		s.run.stopScanned(s.card, drm.ScanResult{Swapped: []string{"DP-1"}})
		// GPU unplug and local device loss stop their outputs this way.
		s.run.forceStop("DP-1")
		if got := s.finish(t); !slices.Equal(got, []string{"removed DP-1"}) {
			t.Fatalf("events %v, want removal only", got)
		}
	})
}

func TestRecoveryClearsRescan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := newSwapRun(t, ctx, nil)
		s.run.stopScanned(s.card, drm.ScanResult{Swapped: []string{"DP-1"}})
		s.run.beginRecovery(ports.ErrDeviceLost)
		if s.run.rescan["DP-1"] || s.run.stopping["DP-1"] {
			t.Fatalf("recovery kept the rescan: %v %v", s.run.rescan, s.run.stopping)
		}
		// Recovery reopens the device and scans once every output stopped.
		<-s.run.set.Stopped
		if err := s.run.set.Finish("DP-1"); err != nil {
			t.Fatal(err)
		}
	})
}
