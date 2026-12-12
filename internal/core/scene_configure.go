package core

import (
	"context"

	"github.com/bnema/neferwl/internal/ports"
)

// configureScene handles client state before drawing the output, including on
// flips of other outputs. The shown placement controls presentation state;
// the matching settled placement controls the size we ask the client to draw.
func (c *Core) configureScene(ctx context.Context, i int, sc *screen, capture *capView) error {
	view := sc.mon.viewport()
	layout, settled := sc.shown, sc.settledLayout
	real := c.previewConfigureLayout(sc)
	for k, p := range layout {
		ps := settled[k]
		if p.Leaving {
			// A window the workspace still holds (a hidden stash
			// window) keeps its last configure: prune would forget it,
			// and its next one would start from nothing. A closed one
			// was forgotten at its unmap and stays so.
			if w, _ := sc.mon.find(p.ID); w != nil {
				c.configures.keep(p.ID)
			}
			continue
		}
		focused := p.Focused && i == c.focusScreen
		// A window a keep-focus output holds stays activated for its client.
		t := configureTarget{output: sc.name(), view: view, focused: focused || p.ID == c.x11.held, captured: capture != nil && capture.window == p.ID, off: sc.off || sc.name() == ""}
		if !p.Hidden && p.Preview == 0 {
			// Only a sized configure needs the client size.
			t.client, t.imposed = c.clientRect(ps), ps.Imposed
		} else if t.captured && p.Hidden {
			// A captured hidden window is sized like its capture.
			t.client = capture.windowSz
		} else if p.Preview > 0 && !p.Hidden {
			if rp, ok := real[p.ID]; ok && !rp.Hidden {
				t.realTiled = !rp.Floating
				t.client = c.clientRect(rp)
			}
		}
		cp, t := c.captureConfigure(sc, ps, t)
		if v, send := c.configures.nextWithCapture(ps, t, cp); send {
			v = c.configures.stamp(v)
			if err := c.command(ctx, v); err != nil {
				return err
			}
			c.configures.mark(v)
		}
		// Preserve command order: a configure precedes any placement for the same window.
		if !p.Hidden && p.Preview == 0 && c.windows.lookup(p.ID).client.Positioned {
			cr := c.clientRect(ps)
			at := Rect{X: sc.x + cr.X, Y: sc.y + cr.Y}
			if old, ok := c.placed[p.ID]; !ok || old != at {
				if err := c.command(ctx, ports.PlaceWindow{ID: p.ID, X: at.X, Y: at.Y}); err != nil {
					return err
				}
				c.placed[p.ID] = at
			}
		}
	}
	return nil
}

// previewConfigureLayout returns scratch valid for this output's configure pass.
func (c *Core) previewConfigureLayout(sc *screen) map[WindowID]Placement {
	if !sc.mon.previewing() {
		return nil
	}
	if c.overviewReal == nil {
		c.overviewReal = make(map[WindowID]Placement)
	}
	clear(c.overviewReal)
	for w := range sc.mon.all() {
		c.realBuf = w.AppendLayout(c.realBuf[:0])
		for _, p := range c.realBuf {
			c.overviewReal[p.ID] = p
		}
	}
	return c.overviewReal
}
