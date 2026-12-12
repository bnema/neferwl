package wayland

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/bnema/go-wayland-bindings/server/xdgshell"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

func TestToplevelStates(t *testing.T) {
	tiled := []xdgshell.ToplevelState{xdgshell.ToplevelStateTiledLeft, xdgshell.ToplevelStateTiledRight, xdgshell.ToplevelStateTiledTop, xdgshell.ToplevelStateTiledBottom}
	tests := []struct {
		name     string
		c        ports.ConfigureWindow
		version  int32
		maximize bool
		want     []xdgshell.ToplevelState
	}{
		{"tiled", ports.ConfigureWindow{Activated: true, Demand: domain.RenderDisplayed}, 2, false, append([]xdgshell.ToplevelState{xdgshell.ToplevelStateActivated}, tiled...)},
		{"tiled screen-sized", ports.ConfigureWindow{Activated: true, Demand: domain.RenderDisplayed}, 2, true, append([]xdgshell.ToplevelState{xdgshell.ToplevelStateActivated, xdgshell.ToplevelStateMaximized}, tiled...)},
		{"tiled v1", ports.ConfigureWindow{Demand: domain.RenderDisplayed}, 1, false, []xdgshell.ToplevelState{xdgshell.ToplevelStateMaximized}},
		{"floating", ports.ConfigureWindow{Floating: true, Activated: true, Demand: domain.RenderDisplayed}, 6, true, []xdgshell.ToplevelState{xdgshell.ToplevelStateActivated}},
		{"fullscreen", ports.ConfigureWindow{Fullscreen: true, Demand: domain.RenderDisplayed}, 6, true, []xdgshell.ToplevelState{xdgshell.ToplevelStateFullscreen}},
		{"hidden tiled v6", ports.ConfigureWindow{}, 6, false, append([]xdgshell.ToplevelState{xdgshell.ToplevelStateSuspended}, tiled...)},
		{"hidden fullscreen v6", ports.ConfigureWindow{Fullscreen: true}, 6, false, []xdgshell.ToplevelState{xdgshell.ToplevelStateFullscreen, xdgshell.ToplevelStateSuspended}},
		{"captured hidden tiled v6", ports.ConfigureWindow{Demand: domain.RenderCaptureOnly}, 6, false, tiled},
		{"hidden floating v5", ports.ConfigureWindow{Floating: true}, 5, false, nil},
		{"imposed floating", ports.ConfigureWindow{Floating: true, Imposed: true, Activated: true, Demand: domain.RenderDisplayed}, 6, false, append([]xdgshell.ToplevelState{xdgshell.ToplevelStateActivated}, tiled...)},
		{"imposed floating screen-sized", ports.ConfigureWindow{Floating: true, Imposed: true, Demand: domain.RenderDisplayed}, 6, true, append([]xdgshell.ToplevelState{xdgshell.ToplevelStateMaximized}, tiled...)},
		{"imposed floating v1", ports.ConfigureWindow{Floating: true, Imposed: true, Demand: domain.RenderDisplayed}, 1, false, []xdgshell.ToplevelState{xdgshell.ToplevelStateMaximized}},
		{"imposed fullscreen", ports.ConfigureWindow{Fullscreen: true, Imposed: true, Demand: domain.RenderDisplayed}, 6, true, []xdgshell.ToplevelState{xdgshell.ToplevelStateFullscreen}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := toplevelStates(tt.c, tt.version, tt.maximize)
			var got []xdgshell.ToplevelState
			for i := 0; i+4 <= len(raw); i += 4 {
				got = append(got, xdgshell.ToplevelState(binary.LittleEndian.Uint32(raw[i:])))
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("states = %v, want %v", got, tt.want)
			}
		})
	}
}
