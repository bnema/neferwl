package core

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

func TestRuntimeVirtualTransactions(t *testing.T) {
	file := domain.Config{Outputs: []domain.OutputConfig{{Name: "tv", Virtual: true, Mode: "640x480"}}}
	a := NewOutputApply(NewOutputOverrides(file, true))
	mode := domain.OutputMode{Width: 1280, Height: 720, RefreshMilli: 60000}
	name, err := a.RuntimeAdd(10, "", mode, "")
	if err != nil || name != "HEADLESS-1" {
		t.Fatalf("add %q %v", name, err)
	}
	if cfg, ok := a.Next(); !ok || len(cfg.Outputs) != 2 {
		t.Fatalf("desired: %+v %v", cfg, ok)
	}
	if ch, _ := a.ReplyOut(make(chan domain.OutputApplied)); ch != nil {
		t.Fatal("reply before reconciliation")
	}
	a.Finished(nil)
	if _, reply := a.ReplyOut(make(chan domain.OutputApplied)); reply.ID != 10 || reply.Err != nil {
		t.Fatal(reply)
	}
	a.ReplySent()
	a.Reload(domain.Config{Outputs: []domain.OutputConfig{{Name: "other", Virtual: true, Mode: "800x600"}}})
	if cfg, ok := a.Next(); !ok || len(cfg.Outputs) != 2 || cfg.Outputs[1].Name != name {
		t.Fatalf("reload dropped runtime: %+v", cfg)
	}
	a.Finished(nil)
	if err := a.RuntimeRemove(11, "other"); !errors.Is(err, ErrRuntimeOutputForbidden) {
		t.Fatal(err)
	}
	if err := a.RuntimeRemove(12, name); err != nil {
		t.Fatal(err)
	}
	if cfg, ok := a.Next(); !ok || len(cfg.Outputs) != 1 {
		t.Fatalf("remove: %+v", cfg)
	}
	failure := errors.New("backend failed")
	a.Finished(failure)
	if cfg, ok := a.Next(); !ok || len(cfg.Outputs) != 2 {
		t.Fatalf("rollback: %+v", cfg)
	}
	a.Finished(nil)
	if _, reply := a.ReplyOut(make(chan domain.OutputApplied)); !errors.Is(reply.Err, failure) {
		t.Fatal(reply)
	}
	a.ReplySent()
	if err := a.RuntimeRemove(13, name); err != nil {
		t.Fatal(err)
	}
	a.Next()
	a.Finished(nil)
	a.ReplySent()
	if len(a.Virtuals()) != 1 {
		t.Fatal(a.Virtuals())
	}
	// A failed addition restores the desired set too.
	if _, err := a.RuntimeAdd(14, name, mode, ""); err != nil {
		t.Fatal(err)
	}
	a.Next()
	a.Finished(failure)
	a.Next()
	a.Finished(nil)
	if len(a.Virtuals()) != 1 {
		t.Fatal(a.Virtuals())
	}
}

// An EDID identity travels into the runtime desired set; an invalid one is
// refused as a bad request and leaves the set unchanged.
func TestRuntimeAddEDIDID(t *testing.T) {
	a := NewOutputApply(NewOutputOverrides(domain.Config{}, true))
	mode := domain.OutputMode{Width: 1280, Height: 720, RefreshMilli: 60000}
	for _, bad := range []string{"a b", "a/b", strings.Repeat("a", 65)} {
		_, err := a.RuntimeAdd(1, "ext", mode, bad)
		if err == nil || RuntimeOutputCode(err) != ports.ControlErrBadRequest {
			t.Fatalf("%q: %v", bad, err)
		}
		if len(a.Virtuals()) != 0 {
			t.Fatalf("%q changed the desired set: %v", bad, a.Virtuals())
		}
	}
	if _, err := a.RuntimeAdd(2, "ext", mode, "10ac0000aaaa0000011e"); err != nil {
		t.Fatal(err)
	}
	a.Next()
	a.Finished(nil)
	if v := a.Virtuals(); len(v) != 1 || v[0].Name != "ext" || v[0].EDIDID != "10ac0000aaaa0000011e" {
		t.Fatalf("virtuals %+v", v)
	}
}

// A runtime output owns its name across reloads: a same-name file settings
// entry merges into it, a same-name virtual declaration is ignored with one
// warning, and the runtime output stays removable.
func TestRuntimeOutputOwnsNameAcrossReloads(t *testing.T) {
	const edid = "10ac0000aaaa0000011e"
	file := domain.Config{Outputs: []domain.OutputConfig{{Name: "tv", Virtual: true, Mode: "640x480"}}}
	state := NewOutputOverrides(file, true)
	a := NewOutputApply(state)
	mode := domain.OutputMode{Width: 1280, Height: 720, RefreshMilli: 60000}
	runtimeMode := domain.FormatOutputMode(mode)
	only := func(cfg domain.Config, name string) domain.OutputConfig {
		t.Helper()
		var found []domain.OutputConfig
		for _, o := range cfg.Outputs {
			if o.Name == name {
				found = append(found, o)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%s entries: %+v", name, cfg.Outputs)
		}
		return found[0]
	}
	runtimeEntry := func(cfg domain.Config, scale float64) {
		t.Helper()
		x := only(cfg, "X")
		if !x.Virtual || x.Mode != runtimeMode || x.EDIDID != edid || x.Scale != scale {
			t.Fatalf("runtime X: %+v, want scale %v", x, scale)
		}
	}
	settle := func() domain.Config {
		t.Helper()
		cfg, ok := a.Next()
		if !ok {
			t.Fatal("no backend work")
		}
		a.Finished(nil)
		if ch, reply := a.ReplyOut(make(chan domain.OutputApplied)); ch != nil {
			if reply.Err != nil {
				t.Fatal(reply)
			}
			a.ReplySent()
		}
		return cfg
	}

	// Add-time collisions with file declarations or heads stay refused.
	if _, err := a.RuntimeAdd(1, "tv", mode, ""); err == nil {
		t.Fatal("add over a file declaration accepted")
	}
	if _, err := a.RuntimeAdd(2, "X", mode, edid); err != nil {
		t.Fatal(err)
	}
	runtimeEntry(settle(), 0)
	state.SetHeads(domain.OutputHeads{Heads: []domain.OutputHead{{Info: domain.OutputInfo{Name: "X", Virtual: true}, Enabled: true, Current: &mode, Modes: []domain.OutputMode{mode}}}})
	transform := domain.BufferTransform(3)
	a.Request(domain.OutputApply{ID: 3, Heads: []domain.HeadChange{{Name: "X", Enabled: true, Scale: 1.5, Transform: &transform}}})
	runtimeEntry(settle(), 1.5)

	// A scale-only entry, as the parser writes it, is a saved scale: the
	// override stays (its transform survives) and takes the file scale.
	scaled := file
	saved := domain.OutputSettingsEntry("X")
	saved.Scale = 2
	scaled.Outputs = append(slices.Clone(file.Outputs), saved)
	a.Reload(scaled)
	cfg := settle()
	runtimeEntry(cfg, 2)
	if only(cfg, "X").Transform != 3 {
		t.Fatalf("scale-only reload dropped the override: %+v", cfg.Outputs)
	}
	// A full reload drops the runtime override; file settings stay merged.
	scaled.Outputs = slices.Clone(scaled.Outputs)
	scaled.Outputs[1].Transform = 1
	a.Reload(scaled)
	cfg = settle()
	runtimeEntry(cfg, 2)
	if only(cfg, "X").Transform != 1 {
		t.Fatalf("file transform not merged: %+v", cfg.Outputs)
	}
	// An override on the merged entry applies once.
	a.Request(domain.OutputApply{ID: 4, Heads: []domain.HeadChange{{Name: "X", Enabled: true, Scale: 3}}})
	runtimeEntry(settle(), 3)
	if w := a.TakeWarnings(); len(w) != 0 {
		t.Fatalf("settings entry warned: %+v", w)
	}

	// A full virtual declaration is shadowed and warned about once.
	declared := file
	declared.Outputs = append(slices.Clone(file.Outputs), domain.OutputConfig{Name: "X", Virtual: true, Mode: "800x600", Scale: 1.25})
	a.Reload(declared)
	runtimeEntry(settle(), 0)
	if w := a.TakeWarnings(); len(w) != 1 || w[0].Name != "X" || !strings.Contains(w[0].Message, "runtime output") {
		t.Fatalf("warnings: %+v", w)
	}
	declared.Layout.Gaps = 4
	a.Reload(declared)
	runtimeEntry(settle(), 0)
	if w := a.TakeWarnings(); len(w) != 0 {
		t.Fatalf("repeated warning: %+v", w)
	}

	// A failed removal rolls back to the single runtime entry.
	if err := a.RuntimeRemove(5, "X"); err != nil {
		t.Fatal(err)
	}
	if x := only(mustNext(t, a), "X"); x.Mode != "800x600" || x.EDIDID != "" {
		t.Fatalf("file declaration not effective: %+v", x)
	}
	a.Finished(errors.New("backend failed"))
	if cfg, ok := a.Next(); !ok {
		t.Fatal("no rollback")
	} else {
		runtimeEntry(cfg, 0)
	}
	a.Finished(nil)
	if _, reply := a.ReplyOut(make(chan domain.OutputApplied)); reply.ID != 5 || reply.Err == nil {
		t.Fatal(reply)
	}
	a.ReplySent()
	runtimeEntry(state.Effective(), 0)
	if w := a.TakeWarnings(); len(w) != 0 {
		t.Fatalf("failed removal warned again: %+v", w)
	}

	// Removal succeeds; the file declaration takes over.
	if err := a.RuntimeRemove(6, "X"); err != nil {
		t.Fatal(err)
	}
	if x := only(settle(), "X"); x.Mode != "800x600" || x.EDIDID != "" || x.Scale != 1.25 {
		t.Fatalf("file declaration after removal: %+v", x)
	}
	if v := a.Virtuals(); len(v) != 2 {
		t.Fatalf("virtuals: %+v", v)
	}
	for _, name := range []string{"X", "tv", "missing"} {
		if err := a.RuntimeRemove(7, name); !errors.Is(err, ErrRuntimeOutputForbidden) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A fixed head is not removable either.
	state.SetHeads(domain.OutputHeads{Heads: []domain.OutputHead{{Info: domain.OutputInfo{Name: "HEADLESS-1"}, Enabled: true, Current: &mode, Modes: []domain.OutputMode{mode}}}})
	if err := a.RuntimeRemove(8, "HEADLESS-1"); !errors.Is(err, ErrRuntimeOutputForbidden) {
		t.Fatal(err)
	}
}

func mustNext(t *testing.T, a *OutputApply) domain.Config {
	t.Helper()
	cfg, ok := a.Next()
	if !ok {
		t.Fatal("no backend work")
	}
	return cfg
}

// A settings-only file entry does not declare an output: a runtime output
// may take its name and gets its settings.
func TestRuntimeAddOverSettingsEntry(t *testing.T) {
	settings := domain.OutputSettingsEntry("X")
	settings.Scale = 2
	a := NewOutputApply(NewOutputOverrides(domain.Config{Outputs: []domain.OutputConfig{settings}}, true))
	mode := domain.OutputMode{Width: 1280, Height: 720, RefreshMilli: 60000}
	if _, err := a.RuntimeAdd(1, "X", mode, ""); err != nil {
		t.Fatal(err)
	}
	cfg := mustNext(t, a)
	if len(cfg.Outputs) != 1 || !cfg.Outputs[0].Virtual || cfg.Outputs[0].Scale != 2 || cfg.Outputs[0].Mode != domain.FormatOutputMode(mode) {
		t.Fatalf("outputs: %+v", cfg.Outputs)
	}
	a.Finished(nil)
	a.ReplySent()
	if _, err := a.RuntimeAdd(2, "X", mode, ""); err == nil {
		t.Fatal("second runtime X accepted")
	}
}
