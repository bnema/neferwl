package drm

import (
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestFocusFlashRequiresComposition(t *testing.T) {
	s, contents := fullscreenScene()
	s.Flash = &domain.FocusFlash{Alpha: 0.5}
	_, reason := scanoutCandidate(s, contents, 200, 100, nil)
	require.Equal(t, "focus_flash", reason)
	s, contents = overlayScene()
	s.Flash = &domain.FocusFlash{Alpha: 0.5}
	_, _, _, reason = overlayCandidate(s, contents, false, nil, nil)
	require.Equal(t, "focus_flash", reason)
}

// The position hint shows over a fullscreen window: composed while it does,
// scanned out again after.
func TestPositionHintRequiresComposition(t *testing.T) {
	hint := domain.PositionHint{Opacity: 1, Workspaces: 1, Counts: [domain.PositionHintMax]uint8{1}}
	s, contents := fullscreenScene()
	s.PositionHint = hint
	_, reason := scanoutCandidate(s, contents, 200, 100, nil)
	require.Equal(t, "position_hint", reason)
	s.PositionHint = domain.PositionHint{}
	_, reason = scanoutCandidate(s, contents, 200, 100, nil)
	require.Empty(t, reason)
	s, contents = overlayScene()
	s.PositionHint = hint
	_, _, _, reason = overlayCandidate(s, contents, false, nil, nil)
	require.Equal(t, "position_hint", reason)
}

func TestSelectionOutlineRequiresComposition(t *testing.T) {
	s, contents := fullscreenScene()
	s.Outline = &domain.SelectionOutline{Radius: 12, Width: 2}
	_, reason := scanoutCandidate(s, contents, 200, 100, nil)
	require.Equal(t, "selection_outline", reason)
	s, contents = overlayScene()
	s.Outline = &domain.SelectionOutline{Radius: 12, Width: 2}
	_, _, _, reason = overlayCandidate(s, contents, false, nil, nil)
	require.Equal(t, "selection_outline", reason)
}
