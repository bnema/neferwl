package supervisor

import (
	"context"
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

// stopEvents stops DP-1 as Scan's result would, runs onStopped and returns
// the output events core receives, in order.
func stopEvents(t *testing.T, swapped bool) []ports.OutputEvent {
	t.Helper()
	var got []ports.OutputEvent
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events := make(chan ports.OutputEvent, 16)
		ch := routing.Channels{Events: events}
		set := routing.NewSet(ctx, nil, ch.Routes())
		defer func() { _ = set.Wait() }()
		log := logging.For(ctx, "drm")
		r := portsmocks.NewMockRenderer(t)
		r.EXPECT().Close().Return().Maybe()
		host := virtuals.New(set, ch, cursors.New(nil, 0), func(int, int) (ports.Renderer, error) { return r, nil }, log)
		// A virtual declared but not started yet: only a scan starts it.
		apply := core.NewOutputApply(core.NewOutputOverrides(domain.Config{Outputs: []domain.OutputConfig{{Name: "tv", Virtual: true, Mode: "10x10"}}}, false))
		card := &drmCard{Card: &drm.Card{}}
		run := outputsRun{ctx: ctx, b: &Backend{}, ch: ch, set: set, virtuals: host, apply: apply, log: log, appLog: log,
			curs: cursors.New(nil, 0), cards: map[string]*drmCard{"DP-1": card}, outputs: map[string]*drm.Output{},
			stopping: map[string]bool{}, swapped: map[string]bool{}, lastHeads: map[*drmCard][]domain.OutputHead{},
			progress: &core.ApplyProgress{}, readySources: map[string]domain.OutputInstance{}, stopReady: map[string]chan struct{}{}}
		if !set.Start(ctx, "DP-1", func(octx context.Context, _ routing.Feed) error { <-octx.Done(); return nil }) {
			t.Fatal("start")
		}
		run.stopping["DP-1"] = false
		run.swapped["DP-1"] = swapped
		set.Outs["DP-1"].Stop()
		stopped := <-set.Stopped
		if err, exit := run.onStopped(stopped); err != nil || exit {
			t.Fatalf("onStopped: %v %v", err, exit)
		}
		synctest.Wait()
		for len(events) > 0 {
			got = append(got, <-events)
		}
		if len(run.swapped)+len(run.stopping) != 0 {
			t.Fatalf("stop bookkeeping retained: %v %v", run.swapped, run.stopping)
		}
	})
	return got
}

func TestSwappedMonitorStopRemovesThenScans(t *testing.T) {
	got := stopEvents(t, true)
	if len(got) < 2 {
		t.Fatalf("events: %+v", got)
	}
	if removed, ok := got[0].(ports.OutputRemoved); !ok || removed.Name != "DP-1" {
		t.Fatalf("first event %+v, want DP-1 removed", got[0])
	}
	// The scan after the removal ran: it started the pending virtual.
	if added, ok := got[1].(ports.OutputAdded); !ok || added.Info.Name != "tv" {
		t.Fatalf("second event %+v, want the scan's output", got[1])
	}
}

func TestUnpluggedOutputStopDoesNotScan(t *testing.T) {
	got := stopEvents(t, false)
	if len(got) != 1 {
		t.Fatalf("events: %+v", got)
	}
	if removed, ok := got[0].(ports.OutputRemoved); !ok || removed.Name != "DP-1" {
		t.Fatalf("event %+v, want DP-1 removed", got[0])
	}
}
