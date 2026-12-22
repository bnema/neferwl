package core

import (
	"github.com/bnema/neferwl/internal/core/layout"
	workspacedomain "github.com/bnema/neferwl/internal/core/workspace"
)

// Core names the workspace vocabulary unqualified: Workspace, Action, Rect,
// the Action values and the cross-workspace operations read the same in every
// core file. This file is the one place that binds those names to
// internal/core/workspace. The import alias workspacedomain keeps the package
// name from clashing with the local variables called workspace.

// WindowID identifies a managed window.
type WindowID = workspacedomain.WindowID

// Rect is a logical-pixel rectangle.
type Rect = workspacedomain.Rect

// Placement describes a window and its presentation geometry.
type Placement = workspacedomain.Placement

// Workspace is the window, focus and presentation model of one workspace.
type Workspace = workspacedomain.Workspace

// Stash is a strip of stashed windows a workspace sees.
type Stash = workspacedomain.Stash

// Float is a floating window and its client size.
type Float = workspacedomain.Float

// Border is an output-local resize hit zone between columns or rows.
type Border = workspacedomain.Border

// Action is a bindable compositor action.
type Action = workspacedomain.Action

// Effect is what a workspace action asks of the monitor.
type Effect = workspacedomain.Effect

// Anchor is an output-local drop zone of a dragged tile.
type Anchor = workspacedomain.Anchor

// OverviewRow is the monitor's provisional selection for one overview row.
type OverviewRow = workspacedomain.OverviewRow

// RowSnapshot is an overview row as first shown, restored on cancel.
type RowSnapshot = workspacedomain.RowSnapshot

// Sizes is a snapshot of column spans and row shares, restored on cancel.
type Sizes = workspacedomain.Sizes

// StackItem is one card of an overview row's stack.
type StackItem = workspacedomain.StackItem

// BorderColumn is workspace.BorderColumn.
const BorderColumn = workspacedomain.BorderColumn

// BorderRow is workspace.BorderRow.
const BorderRow = workspacedomain.BorderRow

// ActionSpawnTerminal is workspace.ActionSpawnTerminal.
const ActionSpawnTerminal = workspacedomain.ActionSpawnTerminal

// ActionFocusColumnLeft is workspace.ActionFocusColumnLeft.
const ActionFocusColumnLeft = workspacedomain.ActionFocusColumnLeft

// ActionFocusColumnRight is workspace.ActionFocusColumnRight.
const ActionFocusColumnRight = workspacedomain.ActionFocusColumnRight

// ActionFocusWindowUp is workspace.ActionFocusWindowUp.
const ActionFocusWindowUp = workspacedomain.ActionFocusWindowUp

// ActionFocusWindowDown is workspace.ActionFocusWindowDown.
const ActionFocusWindowDown = workspacedomain.ActionFocusWindowDown

// ActionMoveColumnLeft is workspace.ActionMoveColumnLeft.
const ActionMoveColumnLeft = workspacedomain.ActionMoveColumnLeft

// ActionMoveColumnRight is workspace.ActionMoveColumnRight.
const ActionMoveColumnRight = workspacedomain.ActionMoveColumnRight

// ActionCycleColumnWidth is workspace.ActionCycleColumnWidth.
const ActionCycleColumnWidth = workspacedomain.ActionCycleColumnWidth

// ActionMaximizeColumn is workspace.ActionMaximizeColumn.
const ActionMaximizeColumn = workspacedomain.ActionMaximizeColumn

// ActionToggleColumnTabbed is workspace.ActionToggleColumnTabbed.
const ActionToggleColumnTabbed = workspacedomain.ActionToggleColumnTabbed

// ActionTabWindowLeft is workspace.ActionTabWindowLeft.
const ActionTabWindowLeft = workspacedomain.ActionTabWindowLeft

// ActionTabWindowRight is workspace.ActionTabWindowRight.
const ActionTabWindowRight = workspacedomain.ActionTabWindowRight

// ActionFocusTabNext is workspace.ActionFocusTabNext.
const ActionFocusTabNext = workspacedomain.ActionFocusTabNext

// ActionFocusTabPrev is workspace.ActionFocusTabPrev.
const ActionFocusTabPrev = workspacedomain.ActionFocusTabPrev

// ActionMoveTabNext is workspace.ActionMoveTabNext.
const ActionMoveTabNext = workspacedomain.ActionMoveTabNext

// ActionMoveTabPrev is workspace.ActionMoveTabPrev.
const ActionMoveTabPrev = workspacedomain.ActionMoveTabPrev

// ActionToggleFullscreen is workspace.ActionToggleFullscreen.
const ActionToggleFullscreen = workspacedomain.ActionToggleFullscreen

// ActionToggleWindowStash is workspace.ActionToggleWindowStash.
const ActionToggleWindowStash = workspacedomain.ActionToggleWindowStash

// ActionToggleStashVisible is workspace.ActionToggleStashVisible.
const ActionToggleStashVisible = workspacedomain.ActionToggleStashVisible

// ActionToggleOverview is workspace.ActionToggleOverview.
const ActionToggleOverview = workspacedomain.ActionToggleOverview

// ActionCloseWindow is workspace.ActionCloseWindow.
const ActionCloseWindow = workspacedomain.ActionCloseWindow

// ActionQuit is workspace.ActionQuit.
const ActionQuit = workspacedomain.ActionQuit

// ActionFocusWorkspacePrev is workspace.ActionFocusWorkspacePrev.
const ActionFocusWorkspacePrev = workspacedomain.ActionFocusWorkspacePrev

// ActionFocusWorkspaceNext is workspace.ActionFocusWorkspaceNext.
const ActionFocusWorkspaceNext = workspacedomain.ActionFocusWorkspaceNext

// ActionMoveColumnToWorkspacePrev is workspace.ActionMoveColumnToWorkspacePrev.
const ActionMoveColumnToWorkspacePrev = workspacedomain.ActionMoveColumnToWorkspacePrev

// ActionMoveColumnToWorkspaceNext is workspace.ActionMoveColumnToWorkspaceNext.
const ActionMoveColumnToWorkspaceNext = workspacedomain.ActionMoveColumnToWorkspaceNext

// ActionMoveWindowToWorkspacePrev is workspace.ActionMoveWindowToWorkspacePrev.
const ActionMoveWindowToWorkspacePrev = workspacedomain.ActionMoveWindowToWorkspacePrev

// ActionMoveWindowToWorkspaceNext is workspace.ActionMoveWindowToWorkspaceNext.
const ActionMoveWindowToWorkspaceNext = workspacedomain.ActionMoveWindowToWorkspaceNext

// ActionFocusMonitorLeft is workspace.ActionFocusMonitorLeft.
const ActionFocusMonitorLeft = workspacedomain.ActionFocusMonitorLeft

// ActionFocusMonitorRight is workspace.ActionFocusMonitorRight.
const ActionFocusMonitorRight = workspacedomain.ActionFocusMonitorRight

// ActionFocusMonitorUp is workspace.ActionFocusMonitorUp.
const ActionFocusMonitorUp = workspacedomain.ActionFocusMonitorUp

// ActionFocusMonitorDown is workspace.ActionFocusMonitorDown.
const ActionFocusMonitorDown = workspacedomain.ActionFocusMonitorDown

// ActionMoveWorkspaceLeft is workspace.ActionMoveWorkspaceLeft.
const ActionMoveWorkspaceLeft = workspacedomain.ActionMoveWorkspaceLeft

// ActionMoveWorkspaceRight is workspace.ActionMoveWorkspaceRight.
const ActionMoveWorkspaceRight = workspacedomain.ActionMoveWorkspaceRight

// ActionMoveWorkspaceToMonitorUp is workspace.ActionMoveWorkspaceToMonitorUp.
const ActionMoveWorkspaceToMonitorUp = workspacedomain.ActionMoveWorkspaceToMonitorUp

// ActionMoveWorkspaceToMonitorDown is workspace.ActionMoveWorkspaceToMonitorDown.
const ActionMoveWorkspaceToMonitorDown = workspacedomain.ActionMoveWorkspaceToMonitorDown

// ActionScaleUp is workspace.ActionScaleUp.
const ActionScaleUp = workspacedomain.ActionScaleUp

// ActionScaleDown is workspace.ActionScaleDown.
const ActionScaleDown = workspacedomain.ActionScaleDown

// ActionConsumeOrExpelLeft is workspace.ActionConsumeOrExpelLeft.
const ActionConsumeOrExpelLeft = workspacedomain.ActionConsumeOrExpelLeft

// ActionConsumeOrExpelRight is workspace.ActionConsumeOrExpelRight.
const ActionConsumeOrExpelRight = workspacedomain.ActionConsumeOrExpelRight

// ActionMoveWindowUp is workspace.ActionMoveWindowUp.
const ActionMoveWindowUp = workspacedomain.ActionMoveWindowUp

// ActionMoveWindowDown is workspace.ActionMoveWindowDown.
const ActionMoveWindowDown = workspacedomain.ActionMoveWindowDown

// ActionMoveWorkspacePrev is workspace.ActionMoveWorkspacePrev.
const ActionMoveWorkspacePrev = workspacedomain.ActionMoveWorkspacePrev

// ActionMoveWorkspaceNext is workspace.ActionMoveWorkspaceNext.
const ActionMoveWorkspaceNext = workspacedomain.ActionMoveWorkspaceNext

// ActionToggleFloating is workspace.ActionToggleFloating.
const ActionToggleFloating = workspacedomain.ActionToggleFloating

// ActionSwitchColumnNext is workspace.ActionSwitchColumnNext.
const ActionSwitchColumnNext = workspacedomain.ActionSwitchColumnNext

// ActionSwitchColumnPrev is workspace.ActionSwitchColumnPrev.
const ActionSwitchColumnPrev = workspacedomain.ActionSwitchColumnPrev

// ActionHint is workspace.ActionHint.
const ActionHint = workspacedomain.ActionHint

// ActionOSDPin is workspace.ActionOSDPin.
const ActionOSDPin = workspacedomain.ActionOSDPin

// ActionToggleHelp is workspace.ActionToggleHelp.
const ActionToggleHelp = workspacedomain.ActionToggleHelp

// ActionResetOutputs is workspace.ActionResetOutputs.
const ActionResetOutputs = workspacedomain.ActionResetOutputs

// FocusWorkspace is workspace.FocusWorkspace.
const FocusWorkspace = workspacedomain.FocusWorkspace

// MoveColumnToWorkspace is workspace.MoveColumnToWorkspace.
const MoveColumnToWorkspace = workspacedomain.MoveColumnToWorkspace

// MoveWindowToWorkspace is workspace.MoveWindowToWorkspace.
const MoveWindowToWorkspace = workspacedomain.MoveWindowToWorkspace

// AnchorNone is workspace.AnchorNone.
const AnchorNone = workspacedomain.AnchorNone

// AnchorEdge is workspace.AnchorEdge.
const AnchorEdge = workspacedomain.AnchorEdge

// AnchorWindow is workspace.AnchorWindow.
const AnchorWindow = workspacedomain.AnchorWindow

// EdgeAlways is workspace.EdgeAlways.
const EdgeAlways = workspacedomain.EdgeAlways

// EdgeIfStuck is workspace.EdgeIfStuck.
const EdgeIfStuck = workspacedomain.EdgeIfStuck

// EdgeFirst is workspace.EdgeFirst.
const EdgeFirst = workspacedomain.EdgeFirst

// StackFloat is workspace.StackFloat.
const StackFloat = workspacedomain.StackFloat

// StackColumns is workspace.StackColumns.
const StackColumns = workspacedomain.StackColumns

// StackColumn is workspace.StackColumn.
const StackColumn = workspacedomain.StackColumn

// ResizeArg calls workspace.ResizeArg.
func ResizeArg(a Action) (axis, step int, ok bool) { return workspacedomain.ResizeArg(a) }

// WorkspaceArg calls workspace.WorkspaceArg.
func WorkspaceArg(a Action) (n int, op workspacedomain.WorkspaceOp, ok bool) {
	return workspacedomain.WorkspaceArg(a)
}

// NamedArg calls workspace.NamedArg.
func NamedArg(a Action) (string, bool) { return workspacedomain.NamedArg(a) }

// ModeArg calls workspace.ModeArg.
func ModeArg(a Action) (string, bool) { return workspacedomain.ModeArg(a) }

// MarkOp is the operation of a mark action.
type MarkOp = workspacedomain.MarkOp

// Mark operations.
const (
	MarkSet    = workspacedomain.MarkSet
	MarkToggle = workspacedomain.MarkToggle
	MarkUnmark = workspacedomain.MarkUnmark
	MarkFocus  = workspacedomain.MarkFocus
	MarkSwap   = workspacedomain.MarkSwap
	MarkMoveTo = workspacedomain.MarkMoveTo
)

// MarkArg calls workspace.MarkArg.
func MarkArg(a Action) (op MarkOp, name string, cmd []string, ok bool) {
	return workspacedomain.MarkArg(a)
}

// SwapWindows calls workspace.SwapWindows.
func SwapWindows(a *Workspace, ida WindowID, b *Workspace, idb WindowID) bool {
	return workspacedomain.SwapWindows(a, ida, b, idb)
}

// MoveTileBelow calls workspace.MoveTileBelow.
func MoveTileBelow(from *Workspace, id WindowID, to *Workspace, target WindowID) bool {
	return workspacedomain.MoveTileBelow(from, id, to, target)
}

// SpawnCommands calls workspace.SpawnCommands.
func SpawnCommands(a Action) (commands [][]string, mark string, ok bool) {
	return workspacedomain.SpawnCommands(a)
}

// StashCommands calls workspace.StashCommands.
func StashCommands(a Action) (commands [][]string, mark string, ok bool) {
	return workspacedomain.StashCommands(a)
}

// MoveFullscreen calls workspace.MoveFullscreen.
func MoveFullscreen(from, to *Workspace, at int) bool {
	return workspacedomain.MoveFullscreen(from, to, at)
}

// MoveColumnTo calls workspace.MoveColumnTo.
func MoveColumnTo(from, to *Workspace, at int) bool {
	return workspacedomain.MoveColumnTo(from, to, at)
}

// MoveWindowTo calls workspace.MoveWindowTo.
func MoveWindowTo(from, to *Workspace, at int) bool {
	return workspacedomain.MoveWindowTo(from, to, at)
}

// MoveFocused calls workspace.MoveFocused.
func MoveFocused(from, to *Workspace, column bool) bool {
	return workspacedomain.MoveFocused(from, to, column)
}

// MoveByRule calls workspace.MoveByRule.
func MoveByRule(from, to *Workspace, id WindowID) { workspacedomain.MoveByRule(from, to, id) }

// Expel calls workspace.Expel.
func Expel(from, to *Workspace, dir int) bool { return workspacedomain.Expel(from, to, dir) }

// Merge calls workspace.Merge.
func Merge(dst, src *Workspace) { workspacedomain.Merge(dst, src) }

// NewFrom calls workspace.NewFrom.
func NewFrom(t *Workspace, id uint64) *Workspace { return workspacedomain.NewFrom(t, id) }

// Drop calls workspace.Drop.
func Drop(src, w *Workspace, id WindowID, a Anchor, px, py int) {
	workspacedomain.Drop(src, w, id, a, px, py)
}

// NeighborSlot calls workspace.NeighborSlot.
func NeighborSlot(axis layout.Axis, u, cs Rect, w *Workspace, before bool, spacing int) (slot Rect, gapAt int) {
	return workspacedomain.NeighborSlot(axis, u, cs, w, before, spacing)
}
