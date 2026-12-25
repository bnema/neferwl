package capture

import (
	"context"
	"slices"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/require"
)

func excludedTestScene() domain.Scene {
	return domain.Scene{
		Seq: 5,
		Windows: []domain.SceneWindow{
			{ID: 1}, {ID: 20, Popup: true, OverLayers: true}, {ID: 21, Popup: true, OverLayers: true}, {ID: 3},
		},
		Layers:  []domain.SceneLayer{{ID: 10, Layer: domain.LayerTop}, {ID: 11, Layer: domain.LayerTop}, {ID: 12, Layer: domain.LayerOverlay}},
		Capture: &domain.SceneCapture{Session: 7, Excluded: []domain.WindowID{10, 20}},
	}
}

func ids(q []domain.CaptureRequest) (out []uint64) {
	for _, r := range q {
		out = append(out, r.ID)
	}
	return out
}

func TestExcludedSceneDropsOnlyExcluded(t *testing.T) {
	p := NewPipeline(context.Background(), make(chan domain.CaptureDone, 1))
	defer p.Close(nil)
	s := excludedTestScene()
	c := p.ExcludedScene(s)
	require.Nil(t, c.Capture)
	require.Zero(t, c.Seq)
	require.Equal(t, []domain.SceneWindow{{ID: 1}, {ID: 21, Popup: true, OverLayers: true}, {ID: 3}}, c.Windows)
	require.Equal(t, []domain.SceneLayer{{ID: 11, Layer: domain.LayerTop}, {ID: 12, Layer: domain.LayerOverlay}}, c.Layers)
	// The displayed scene is not mutated.
	require.Len(t, s.Windows, 4)
	require.Len(t, s.Layers, 3)
	require.NotNil(t, s.Capture)
	require.Equal(t, uint64(5), s.Seq)
}

func TestSplitNoAlloc(t *testing.T) {
	p := NewPipeline(context.Background(), make(chan domain.CaptureDone, 1))
	defer p.Close(nil)
	for name, s := range map[string]domain.Scene{"no capture": {Windows: excludedTestScene().Windows}, "exclusion": excludedTestScene()} {
		reqs := make([]domain.CaptureRequest, 3)
		for i := range reqs {
			reqs[i].ID = uint64(i + 1)
		}
		if allocs := testing.AllocsPerRun(100, func() {
			_ = p.ExcludedScene(s)
			p.Split(s, reqs)
		}); allocs != 0 {
			t.Fatalf("%s: %.1f allocs, want 0", name, allocs)
		}
	}
}

func TestSplitOrdersAndFailsClosed(t *testing.T) {
	replies := make(chan domain.CaptureDone, 8)
	p := NewPipeline(context.Background(), replies)
	defer p.Close(nil)
	s := excludedTestScene()
	s.Capture.Revision = 1
	reqs := []domain.CaptureRequest{
		{ID: 1, Exclude: true, Session: 7, CaptureRevision: 1},
		{ID: 2},
		{ID: 3, Exclude: true, Session: 8, CaptureRevision: 1}, // another session: never served
		{ID: 4, Exclude: true, Session: 7, CaptureRevision: 1},
		{ID: 5},
	}
	normal, excluded, hidden := p.Split(s, reqs)
	require.ElementsMatch(t, []uint64{2, 5}, ids(normal))
	require.ElementsMatch(t, []uint64{1, 4}, ids(excluded))
	require.Empty(t, hidden)
	for _, q := range excluded {
		require.True(t, q.Exclude)
	}
	got := awaitCapture(t, replies)
	require.Equal(t, uint64(3), got.ID)
	require.ErrorIs(t, got.Err, ErrSessionInactive)
	for _, q := range reqs[len(normal)+len(excluded):] {
		require.True(t, Handed(q), "tail must be zeroed")
	}
}

func TestSplitExcludeWithoutSceneExclusionFails(t *testing.T) {
	replies := make(chan domain.CaptureDone, 4)
	p := NewPipeline(context.Background(), replies)
	defer p.Close(nil)
	s := excludedTestScene()
	s.Capture = nil
	normal, excluded, _ := p.Split(s, []domain.CaptureRequest{{ID: 1, Exclude: true, Session: 7}, {ID: 2}})
	require.Equal(t, []uint64{2}, ids(normal))
	require.Empty(t, excluded)
	got := awaitCapture(t, replies)
	require.Equal(t, uint64(1), got.ID)
	require.ErrorIs(t, got.Err, ErrSessionInactive)
}

// An exclusion with nothing to hide in the scene is served from the displayed
// frame: no second composition.
func TestSplitNoSecondCompositionWhenNothingExcludedIsShown(t *testing.T) {
	p := NewPipeline(context.Background(), make(chan domain.CaptureDone, 1))
	defer p.Close(nil)
	s := excludedTestScene()
	s.Capture.Excluded = []domain.WindowID{99}
	normal, excluded, _ := p.Split(s, []domain.CaptureRequest{{ID: 1, Exclude: true, Session: 7}, {ID: 2}})
	require.Len(t, normal, 2)
	require.Empty(t, excluded)
}

// Every other capture keeps the HUD, even while an exclusion is live.
func TestSplitStandardCapturesKeepExclusionScene(t *testing.T) {
	p := NewPipeline(context.Background(), make(chan domain.CaptureDone, 1))
	defer p.Close(nil)
	normal, excluded, _ := p.Split(excludedTestScene(), []domain.CaptureRequest{{ID: 1}, {ID: 2}})
	require.Len(t, normal, 2)
	require.Empty(t, excluded)
}

// A request stamped with a revision the scene has not reached is refused:
// the scene's exclusion list may predate a newly mapped HUD layer.
func TestSplitStaleRevisionFailsClosed(t *testing.T) {
	replies := make(chan domain.CaptureDone, 4)
	p := NewPipeline(context.Background(), replies)
	defer p.Close(nil)
	s := excludedTestScene()
	s.Capture.Revision = 3
	normal, excluded, _ := p.Split(s, []domain.CaptureRequest{
		{ID: 1, Exclude: true, Session: 7, CaptureRevision: 4},
		{ID: 2, Exclude: true, Session: 7, CaptureRevision: 3},
		{ID: 3, Exclude: true, Session: 7, CaptureRevision: 2},
	})
	require.Empty(t, normal)
	require.Len(t, excluded, 2)
	got := awaitCapture(t, replies)
	require.Equal(t, uint64(1), got.ID)
	require.ErrorIs(t, got.Err, ErrSessionStale)
}

// A workspace request is served only if its workspace is still where the
// request expected: on screen (Shown), or the one rendered off screen.
func TestSplitWorkspaceMovedFailsClosed(t *testing.T) {
	replies := make(chan domain.CaptureDone, 8)
	p := NewPipeline(context.Background(), replies)
	defer p.Close(nil)
	s := domain.Scene{Capture: &domain.SceneCapture{Shown: 3, Workspace: 4}}
	reqs := []domain.CaptureRequest{
		{ID: 1, Workspace: 3},                  // on screen, still shown
		{ID: 2, Workspace: 4, OffScreen: true}, // off screen, still rendered
		{ID: 3, Workspace: 4},                  // was on screen, now hidden
		{ID: 4, Workspace: 3, OffScreen: true}, // was hidden, now shown
		{ID: 5, Workspace: 9, OffScreen: true}, // not rendered at all
		{ID: 6},
	}
	normal, excluded, hidden := p.Split(s, reqs)
	require.ElementsMatch(t, []uint64{1, 6}, ids(normal))
	require.Empty(t, excluded)
	require.Equal(t, []uint64{2}, ids(hidden))
	failed := map[uint64]bool{}
	for range 3 {
		d := awaitCapture(t, replies)
		require.ErrorIs(t, d.Err, ErrWorkspaceMoved)
		failed[d.ID] = true
	}
	require.Equal(t, map[uint64]bool{3: true, 4: true, 5: true}, failed)
	// Without any capture state no workspace request is served.
	normal, _, hidden = p.Split(domain.Scene{}, []domain.CaptureRequest{{ID: 7, Workspace: 3}})
	require.Empty(t, normal)
	require.Empty(t, hidden)
	require.ErrorIs(t, awaitCapture(t, replies).Err, ErrWorkspaceMoved)
}

// A window request is served off screen only while the scene renders that
// window; any other is failed, never served from the displayed frame.
func TestSplitWindowFailsClosed(t *testing.T) {
	replies := make(chan domain.CaptureDone, 8)
	p := NewPipeline(context.Background(), replies)
	defer p.Close(nil)
	s := domain.Scene{Capture: &domain.SceneCapture{Window: 7}}
	reqs := []domain.CaptureRequest{
		{ID: 1, Window: 7, OffScreen: true}, // rendered
		{ID: 2, Window: 8, OffScreen: true}, // another window
		{ID: 3, Window: 7},                  // never on screen
	}
	normal, excluded, hidden := p.Split(s, reqs)
	require.Empty(t, normal)
	require.Empty(t, excluded)
	require.Equal(t, []uint64{1}, ids(hidden))
	for range 2 {
		require.ErrorIs(t, awaitCapture(t, replies).Err, ErrWorkspaceMoved)
	}
}

func TestPositionHintRemovedFromPlainCapture(t *testing.T) {
	s := domain.Scene{PositionHint: domain.PositionHint{Opacity: 1, Workspaces: 1, Counts: [16]uint8{1}}}
	require.True(t, s.PositionHint.Shown())
	require.False(t, plain(s).PositionHint.Shown())
	p := NewPipeline(context.Background(), make(chan domain.CaptureDone, 1))
	defer p.Close(nil)
	s.Capture = &domain.SceneCapture{Session: 7}
	normal, excluded, _ := p.Split(s, []domain.CaptureRequest{{ID: 1, Exclude: true, Session: 7}})
	require.Empty(t, normal)
	require.Len(t, excluded, 1)
}

func TestDropPreviewAndProxyRemovedFromPlainCapture(t *testing.T) {
	s := domain.Scene{
		Windows: []domain.SceneWindow{
			{ID: 1, Rect: domain.Rect{W: 10, H: 10}},
			{ID: 2, Proxy: true, Rect: domain.Rect{X: 20, W: 5, H: 5}},
			{ID: 3, Rect: domain.Rect{X: 30, W: 10, H: 10}},
		},
		DropPreview: &domain.DropPreview{Rect: domain.Rect{W: 10, H: 10}, Thumb: 2},
	}
	orig := slices.Clone(s.Windows)
	got := plain(s)
	require.Nil(t, got.DropPreview)
	require.Equal(t, []domain.WindowID{1, 3}, windowIDs(got.Windows))
	require.Equal(t, orig, s.Windows, "the displayed scene's windows are left intact")

	// SubmitPlain's derivation: no allocation once warm, and the excluded
	// scene strips them too.
	p := &Pipeline{}
	_ = p.plainScene(s)
	if n := testing.AllocsPerRun(100, func() { _ = p.plainScene(s) }); n != 0 {
		t.Fatalf("plain scene allocated %v times", n)
	}
	var c excluder
	ex := c.scene(s)
	require.Nil(t, ex.DropPreview)
	require.Equal(t, []domain.WindowID{1, 3}, windowIDs(ex.Windows))

	// A scene without proxies keeps its own slice.
	s.Windows = s.Windows[:1]
	require.Same(t, &s.Windows[0], &plain(s).Windows[0])
}

func windowIDs(ws []domain.SceneWindow) []domain.WindowID {
	ids := make([]domain.WindowID, 0, len(ws))
	for _, w := range ws {
		ids = append(ids, w.ID)
	}
	return ids
}
