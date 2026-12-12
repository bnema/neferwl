package core

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

func TestRenderDemandDecision(t *testing.T) {
	tests := []struct {
		name                           string
		protected, off, shown, capture bool
		want                           domain.RenderDemand
	}{
		{name: "shown", shown: true, want: domain.RenderDisplayed},
		{name: "shown and captured", shown: true, capture: true, want: domain.RenderDisplayed},
		{name: "hidden", want: domain.RenderSuspended},
		{name: "hidden but captured", capture: true, want: domain.RenderCaptureOnly},
		{name: "output off", off: true, shown: true, want: domain.RenderSuspended},
		// A capture of an output that is off fails: nobody needs the frames.
		{name: "output off and captured", off: true, shown: true, capture: true, want: domain.RenderSuspended},
		{name: "locked", protected: true, shown: true, want: domain.RenderSuspended},
		{name: "locked and captured", protected: true, shown: true, capture: true, want: domain.RenderSuspended},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, renderDemand(tc.protected, tc.off, tc.shown, tc.capture))
		})
	}
}

// demandConfigures drains the configures c sent, by window, last one wins.
func demandConfigures(c *Core, commands chan ports.ClientCommand) map[WindowID]ports.ConfigureWindow {
	got := map[WindowID]ports.ConfigureWindow{}
	add := func(cmd ports.ClientCommand) {
		if v, ok := unwrapSecurity(cmd).(ports.ConfigureWindow); ok {
			got[v.ID] = v
		}
	}
	for len(commands) > 0 {
		add(<-commands)
	}
	for _, cmd := range takeAll(&c.out) {
		add(cmd)
	}
	return got
}

// configureCommands drains the configures c sent for id, in order, keeping
// duplicates.
func configureCommands(c *Core, commands chan ports.ClientCommand, id WindowID) []ports.ConfigureWindow {
	var got []ports.ConfigureWindow
	add := func(cmd ports.ClientCommand) {
		if v, ok := unwrapSecurity(cmd).(ports.ConfigureWindow); ok && v.ID == id {
			got = append(got, v)
		}
	}
	for len(commands) > 0 {
		add(<-commands)
	}
	for _, cmd := range takeAll(&c.out) {
		add(cmd)
	}
	return got
}

// lockRig is a published one-output desktop whose session security state the
// test switches through *state.
func lockRig(t *testing.T) (*Core, chan ports.ClientCommand, *domain.SecurityState) {
	c := publishRig(t, 1)
	commands := make(chan ports.ClientCommand, 256)
	c.ch.Commands = commands
	state := &domain.SecurityState{}
	gate := portsmocks.NewMockSessionSecurity(t)
	gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState { return *state }).Maybe()
	c.opts.Security = gate
	require.NoError(t, c.publish(context.Background()))
	<-c.ch.Scenes
	return c, commands, state
}

func TestLockSuspendsEveryWindowAndUnlockRestoresThem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		desktop := demandConfigures(c, commands)
		require.NotEmpty(t, desktop)
		displayed := 0
		for _, v := range desktop {
			if v.Demand.Displayed() {
				displayed++
			}
		}
		require.Positive(t, displayed, "some window is on screen before the lock")

		*state = domain.SecurityState{Generation: 1, Protected: true}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		locked := demandConfigures(c, commands)
		for id, before := range desktop {
			v, ok := locked[id]
			if !before.Demand.Suspended() {
				require.True(t, ok, "window %d not told it is suspended", id)
			}
			if !ok {
				continue
			}
			require.Equal(t, domain.RenderSuspended, v.Demand, "window %d", id)
			require.False(t, v.Activated, "window %d: the lock holds the keyboard", id)
			// Size and state stay for unlock.
			v.Demand, v.Serial, v.Activated = 0, 0, false
			before.Demand, before.Serial, before.Activated = 0, 0, false
			require.Equal(t, before, v, "window %d", id)
		}
		require.Empty(t, c.configures.pending, "a suspended window awaits no commit")

		// Later protected publishes send nothing more.
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.Empty(t, demandConfigures(c, commands))

		*state = domain.SecurityState{Generation: 2}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		unlocked := demandConfigures(c, commands)
		for id, before := range desktop {
			v, ok := unlocked[id]
			require.True(t, ok, "window %d not configured again after unlock", id)
			require.Equal(t, before.Demand, v.Demand, "window %d", id)
		}
	})
}

func TestWindowMappedUnderLockIsSuspendedFromItsFirstConfigure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		demandConfigures(c, commands)
		*state = domain.SecurityState{Generation: 1, Protected: true}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		demandConfigures(c, commands)

		const id = WindowID(99)
		c.mapLineage(ports.WindowMapped{ID: id})
		c.screens[0].mon.AddWindow(id)
		c.screens[0].arrange()
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		v, ok := demandConfigures(c, commands)[id]
		require.True(t, ok, "a window mapped under the lock gets its first configure")
		require.Equal(t, domain.RenderSuspended, v.Demand)
		require.Equal(t, "A", v.Output)

		*state = domain.SecurityState{Generation: 2}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		v, ok = demandConfigures(c, commands)[id]
		require.True(t, ok)
		require.NotEqual(t, domain.RenderSuspended, v.Demand, "shown again at unlock")
	})
}

func TestLockAnswersRefusedStateRequestAtUnlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		demandConfigures(c, commands)
		*state = domain.SecurityState{Generation: 1, Protected: true}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		v, ok := demandConfigures(c, commands)[1]
		require.True(t, ok, "window 1 not suspended")
		require.Equal(t, domain.RenderSuspended, v.Demand)

		// A request refused once the lock has settled waits for unlock.
		require.True(t, c.blockProtected(ports.WindowFullscreenRequest{ID: 1, Fullscreen: true}))
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.Empty(t, demandConfigures(c, commands))
		require.True(t, c.configures.answer[1])
		// A configure sent under the lock (the output resized) does not
		// answer it: the answer goes with unlock.
		c.addScreen(domain.OutputInfo{Name: "A", Width: 280, Height: 200})
		c.screens[0].arrange()
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		_, resized := demandConfigures(c, commands)[1]
		require.True(t, resized, "window 1 resized under the lock")
		require.True(t, c.configures.answer[1])

		*state = domain.SecurityState{Generation: 2}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		sent := configureCommands(c, commands, 1)
		require.Len(t, sent, 1, "the refused request is answered once at unlock")
		require.False(t, sent[0].Fullscreen)
		require.False(t, c.configures.answer[1])
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.NotContains(t, demandConfigures(c, commands), WindowID(1), "answered once")
	})
}

func TestLockDeactivatesWindowsOutsideAnyLayout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		demandConfigures(c, commands)
		// A configured window no layout holds any more, last seen activated.
		const id = WindowID(77)
		c.configures.sent[id] = ports.ConfigureWindow{ID: id, Width: 10, Height: 10, Activated: true, Output: "A", Demand: domain.RenderSuspended}
		*state = domain.SecurityState{Generation: 1, Protected: true}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		v, ok := demandConfigures(c, commands)[id]
		require.True(t, ok)
		require.False(t, v.Activated)
		require.Equal(t, domain.RenderSuspended, v.Demand)
		require.Equal(t, 10, v.Width, "keeps its size")
	})
}

func TestNoOutputSuspendsWindowsAndLockConfiguresNewOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		desktop := demandConfigures(c, commands)
		c.removeScreen("A")
		require.Empty(t, c.screens[0].name(), "only the placeholder is left")
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		gone := demandConfigures(c, commands)
		displayed := 0
		for id, before := range desktop {
			if before.Demand.Displayed() {
				displayed++
				v, ok := gone[id]
				require.True(t, ok, "window %d not configured when its output left", id)
				require.Equal(t, domain.RenderSuspended, v.Demand, "window %d with no output", id)
			}
		}
		require.Positive(t, displayed)

		*state = domain.SecurityState{Generation: 1, Protected: true}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		demandConfigures(c, commands)
		const id = WindowID(99)
		c.mapLineage(ports.WindowMapped{ID: id})
		c.screens[0].mon.AddWindow(id)
		c.screens[0].arrange()
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		v, ok := demandConfigures(c, commands)[id]
		require.True(t, ok, "mapped under the lock with no output: still configured")
		require.Equal(t, domain.RenderSuspended, v.Demand)
	})
}

// placeCommands drains the PlaceWindow commands c sent for id.
func placeCommands(c *Core, commands chan ports.ClientCommand, id WindowID) int {
	n := 0
	count := func(cmd ports.ClientCommand) {
		if v, ok := unwrapSecurity(cmd).(ports.PlaceWindow); ok && v.ID == id {
			n++
		}
	}
	for len(commands) > 0 {
		count(<-commands)
	}
	for _, cmd := range takeAll(&c.out) {
		count(cmd)
	}
	return n
}

func TestEpochChangeResendsPlacements(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		// Window 1 is an X11 window: core places it.
		rec := c.windows.at(1)
		rec.client.ID, rec.client.Positioned = 1, true
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.Equal(t, 1, placeCommands(c, commands, 1))

		*state = domain.SecurityState{Generation: 1}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.Equal(t, 1, placeCommands(c, commands, 1), "the unchanged placement is sent again under the new epoch")
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.Zero(t, placeCommands(c, commands, 1), "once")
	})
}

func TestEpochChangeResendsUnchangedConfigures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, state := lockRig(t)
		desktop := demandConfigures(c, commands)
		// A new epoch without protection: the display dropped whatever was
		// queued under the old one, so everything goes out again.
		*state = domain.SecurityState{Generation: 1}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		again := demandConfigures(c, commands)
		for id := range desktop {
			require.Contains(t, again, id)
		}
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		require.Empty(t, demandConfigures(c, commands), "resent once only")
	})
}

func TestOutputOffSuspendsItsWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, commands, _ := lockRig(t)
		desktop := demandConfigures(c, commands)
		displayed := 0
		c.screens[0].off = true
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		off := demandConfigures(c, commands)
		for id, before := range desktop {
			if before.Demand.Displayed() {
				displayed++
				v, ok := off[id]
				require.True(t, ok, "window %d not configured at power-off", id)
				require.Equal(t, domain.RenderSuspended, v.Demand, "window %d", id)
			}
		}
		require.Positive(t, displayed)
		c.screens[0].off = false
		require.NoError(t, c.publish(context.Background()))
		<-c.ch.Scenes
		on := demandConfigures(c, commands)
		for id, before := range desktop {
			if before.Demand.Displayed() {
				require.Equal(t, domain.RenderDisplayed, on[id].Demand, "window %d", id)
			}
		}
	})
}
