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
		stopping: map[string]bool{}, swapped: map[string]bool{}, lastHeads: map[*drmCard][]domain.OutputHead{},
		progress: &core.ApplyProgress{}, readySources: map[string]domain.OutputInstance{}, stopReady: map[string]chan struct{}{}}
	if !set.Start(ctx, "DP-1", func(octx context.Context, _ routing.Feed) error { <-octx.Done(); return stopErr }) {
		t.Fatal("start")
	}
	return &swapRun{run: run, card: card, events: events}
}

// finish handles DP-1's stop and returns core's events as "kind name".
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
			got = append(got, "hdr "+ev.Output)
		default:
			got = append(got, fmt.Sprintf("%T", ev))
		}
	}
	if len(s.run.swapped)+len(s.run.stopping) != 0 {
		t.Fatalf("stop bookkeeping retained: %v %v", s.run.swapped, s.run.stopping)
	}
	return got
}

// Removal first, then the scan's outputs: core never keeps DP-1's screen.
var removedThenScanned = []string{"removed DP-1", "added tv", "hdr tv"}

func TestSwapStopRemovesThenScans(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scans []drm.ScanResult
		err   error
		want  []string
	}{
		{"swap", []drm.ScanResult{{Swapped: []string{"DP-1"}}}, nil, removedThenScanned},
		{"unplug", []drm.ScanResult{{Removed: []string{"DP-1"}}}, nil, []string{"removed DP-1"}},
		// The monitor came back (or another took the port) before the stop.
		{"pending removal then swap", []drm.ScanResult{{Removed: []string{"DP-1"}}, {Swapped: []string{"DP-1"}}}, nil, removedThenScanned},
		// A restart would keep the screen; the swap turns it into a removal.
		{"pending restart then swap", []drm.ScanResult{{Replaced: []string{"DP-1"}}, {Swapped: []string{"DP-1"}}}, nil, removedThenScanned},
		// A failed output is not reopened until the next hotplug.
		{"swap with error", []drm.ScanResult{{Swapped: []string{"DP-1"}}}, errors.New("renderer failed"), []string{"removed DP-1"}},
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

func TestForcedStopClearsSwap(t *testing.T) {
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

func TestRecoveryClearsSwap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := newSwapRun(t, ctx, nil)
		s.run.stopScanned(s.card, drm.ScanResult{Swapped: []string{"DP-1"}})
		s.run.beginRecovery(ports.ErrDeviceLost)
		if s.run.swapped["DP-1"] || s.run.stopping["DP-1"] {
			t.Fatalf("recovery kept the swap: %v %v", s.run.swapped, s.run.stopping)
		}
		// Recovery reopens the device and scans once every output stopped.
		<-s.run.set.Stopped
		if err := s.run.set.Finish("DP-1"); err != nil {
			t.Fatal(err)
		}
	})
}
