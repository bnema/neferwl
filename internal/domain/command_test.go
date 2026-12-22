package domain

import (
	"reflect"
	"strings"
	"testing"
)

func TestCommands(t *testing.T) {
	seen := map[string]bool{}
	for _, spec := range Commands() {
		if seen[spec.Name] || spec.Name == "" || spec.Summary == "" {
			t.Fatalf("invalid/duplicate spec: %+v", spec)
		}
		seen[spec.Name] = true
		got, ok := LookupCommand(spec.Name)
		if !ok || got != spec {
			t.Fatalf("lookup %q = %+v, %v", spec.Name, got, ok)
		}
		if spec.Kind == CommandAction || spec.Kind == CommandActionArg {
			want := CapAct
			switch spec.Name {
			case "spawn", "stash", "spawn-terminal", "quit", "reset-outputs":
				want = CapAdmin
			}
			if spec.Caps != want {
				t.Errorf("%s caps = %v", spec.Name, spec.Caps)
			}
		}
		if spec.Kind == CommandActionArg {
			if spec.Arg == "" {
				t.Errorf("missing argument description: %s", spec.Name)
			}
			got, ok = LookupCommand(spec.Name + " example with spaces")
			if !ok || got != spec {
				t.Errorf("prefix lookup failed: %s", spec.Name)
			}
		}
	}
	for _, tc := range []struct {
		name string
		kind CommandKind
		caps Caps
	}{
		{"state", CommandQuery, CapRead}, {"subscribe", CommandQuery, CapRead}, {"key", CommandInject, CapInput},
		{"type", CommandInject, CapInput}, {"pointer", CommandInject, CapInput},
		{"swipe", CommandInject, CapInput}, {"shot", CommandShot, CapCapture},
	} {
		spec, ok := LookupCommand(tc.name)
		if !ok || spec.Kind != tc.kind || spec.Caps != tc.caps {
			t.Errorf("%s = %+v", tc.name, spec)
		}
	}
	for _, text := range []string{"", "unknown", "focus-workspaceX 2", "focus-workspace ", "spawn\tfoot", "quit now", "state extra", "subscribe extra"} {
		if _, ok := LookupCommand(text); ok {
			t.Errorf("accepted %q", text)
		}
	}
	copy := Commands()
	copy[0].Name = "changed"
	if Commands()[0].Name == "changed" {
		t.Fatal("catalog aliases returned slice")
	}
	if CapsAll != CapRead|CapAct|CapInput|CapCapture|CapAdmin {
		t.Fatal("CapsAll")
	}
}

func TestWaitLevel(t *testing.T) {
	for _, level := range []WaitLevel{WaitCommitted, WaitSettled, WaitPresented} {
		got, err := ParseWaitLevel(level.String())
		if err != nil || got != level {
			t.Errorf("round trip %v: %v %v", level, got, err)
		}
	}
	for _, text := range []string{"", "idle", "SETTLED", "settled "} {
		if _, err := ParseWaitLevel(text); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	if DefaultWait != WaitSettled || WaitLevel(99).String() != "WaitLevel(99)" {
		t.Fatal("wait defaults/unknown")
	}
}

func TestUntilMark(t *testing.T) {
	for text, want := range map[string]Until{
		"window-mapped mark=a": {Kind: UntilWindowMapped, Mark: "a"},
		"focused mark=a":       {Kind: UntilFocused, Mark: "a"},
	} {
		if got, err := ParseUntil(text); err != nil || got != want {
			t.Errorf("%q: %+v, %v", text, got, err)
		}
	}
	mapped := Until{Kind: UntilWindowMapped, Mark: "a"}
	plain := WindowState{ID: 1}
	marked := WindowState{ID: 1, Marks: "a b"}
	other := WindowState{ID: 2, Marks: "a"}
	for _, tc := range []struct {
		name          string
		before, after State
		want          bool
	}{
		{"mark added on an existing window", State{Windows: []WindowState{plain}}, State{Windows: []WindowState{marked}}, true},
		{"new window mapped with the mark", State{Windows: []WindowState{plain}}, State{Windows: []WindowState{plain, other}}, true},
		{"mark held before and after", State{Windows: []WindowState{marked}}, State{Windows: []WindowState{marked}}, false},
		{"mark moved to another window", State{Windows: []WindowState{marked, {ID: 2}}}, State{Windows: []WindowState{plain, other}}, true},
		{"no holder", State{}, State{Windows: []WindowState{plain}}, false},
	} {
		if got := mapped.Holds(tc.before, tc.after); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	focused := Until{Kind: UntilFocused, Mark: "a"}
	if !focused.Holds(State{}, State{Window: &marked}) || focused.Holds(State{}, State{Window: &plain}) || focused.Holds(State{}, State{}) {
		t.Error("focused mark")
	}
}

func TestUntil(t *testing.T) {
	window := WindowState{ID: 12, AppID: "foot"}
	state := State{Window: &window, Windows: []WindowState{window}}
	for _, tc := range []struct {
		text         string
		want         Until
		holds, empty bool
	}{
		{"window-mapped app_id=foot", Until{Kind: UntilWindowMapped, AppID: "foot"}, true, false},
		{"window-mapped app_id=x", Until{Kind: UntilWindowMapped, AppID: "x"}, false, false},
		{"focused app_id=foot", Until{Kind: UntilFocused, AppID: "foot"}, true, false},
		{"focused app_id=x", Until{Kind: UntilFocused, AppID: "x"}, false, false},
		{"unmapped id=12", Until{Kind: UntilUnmapped, Window: 12}, false, true},
		{"unmapped id=13", Until{Kind: UntilUnmapped, Window: 13}, false, false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got, err := ParseUntil(tc.text)
			if err != nil || got != tc.want {
				t.Fatalf("parse = %+v, %v", got, err)
			}
			if got.Holds(State{}, state) != tc.holds || got.Holds(state, State{}) != tc.empty {
				t.Fatal("predicate result")
			}
		})
	}
	for _, text := range []string{"", "idle", "focused", "focused id=12", "window-mapped", "window-mapped app_id=", "unmapped", "unmapped app_id=x", "unmapped id=0", "unmapped id=-1", "unmapped id=18446744073709551616", "unmapped id=x", "focused app_id=x extra", "unmapped mark=a", "focused mark=a:b", "window-mapped mark="} {
		if _, err := ParseUntil(text); err == nil {
			t.Errorf("accepted %q", text)
		} else if !strings.Contains(err.Error(), "want 'window-mapped app_id=<id>|mark=<name>'") {
			t.Errorf("%q: error %v lacks the syntax", text, err)
		}
	}
	for _, u := range []Until{{}, {Kind: UntilFocused}, {Kind: UntilUnmapped}, {Kind: UntilKind(99)}} {
		if u.Holds(State{}, State{}) {
			t.Errorf("invalid predicate holds: %+v", u)
		}
	}
}

func TestDiffState(t *testing.T) {
	a, b := WindowState{ID: 1}, WindowState{ID: 2}
	before := State{Window: &a, Windows: []WindowState{a}, Outputs: []OutputState{{Name: "DP-1", Active: 1, WorkspaceID: 1}}}
	after := State{Window: &b, Windows: []WindowState{b}, Outputs: []OutputState{{Name: "DP-1", Active: 2, WorkspaceID: 2}, {Name: "DP-2", Workspace: "dev", WorkspaceID: 3}}}
	for _, tc := range []struct {
		name          string
		before, after State
		want          StateDiff
	}{
		{"empty", State{}, State{}, StateDiff{}},
		{"unchanged", before, before, StateDiff{FocusFrom: 1, FocusTo: 1}},
		{"changes", before, after, StateDiff{Mapped: []WindowID{2}, Unmapped: []WindowID{1}, FocusFrom: 1, FocusTo: 2, FocusChanged: true, Workspaces: []string{"DP-1:2", "DP-2:dev"}}},
		{"removed", before, State{}, StateDiff{Unmapped: []WindowID{1}, FocusFrom: 1, FocusChanged: true}},
		{"added", State{}, before, StateDiff{Mapped: []WindowID{1}, FocusTo: 1, FocusChanged: true, Workspaces: []string{"DP-1:1"}}},
		{"workspace identity", State{Outputs: []OutputState{{Name: "DP-1", Active: 1, WorkspaceID: 1}}}, State{Outputs: []OutputState{{Name: "DP-1", Active: 1, WorkspaceID: 9}}}, StateDiff{Workspaces: []string{"DP-1:1"}}},
		{"metadata ignored", State{Windows: []WindowState{{ID: 1}}}, State{Windows: []WindowState{{ID: 1, AppID: "new"}}}, StateDiff{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DiffState(tc.before, tc.after); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCommandKindString(t *testing.T) {
	for _, tc := range []struct {
		kind CommandKind
		want string
	}{
		{CommandAction, "action"}, {CommandActionArg, "action-arg"},
		{CommandQuery, "query"}, {CommandInject, "inject"}, {CommandShot, "shot"},
		{CommandKind(255), "CommandKind(255)"},
	} {
		if got := tc.kind.String(); got != tc.want {
			t.Errorf("kind %d = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestUntilRelativeToBefore(t *testing.T) {
	old := WindowState{ID: 1, AppID: "foot"}
	before := State{Windows: []WindowState{old}, Window: &old}
	mapped := Until{Kind: UntilWindowMapped, AppID: "foot"}
	if mapped.Holds(before, before) {
		t.Fatal("existing match satisfied mapped")
	}
	now := State{Windows: []WindowState{old, {ID: 2, AppID: "foot"}}}
	if !mapped.Holds(before, now) {
		t.Fatal("new match did not satisfy mapped")
	}
	removed := Until{Kind: UntilUnmapped, Window: 1}
	if removed.Holds(State{}, State{}) || removed.Holds(before, before) || !removed.Holds(before, State{}) {
		t.Fatal("unmapped must transition from present to absent")
	}
	if !(Until{Kind: UntilFocused, AppID: "foot"}).Holds(before, before) {
		t.Fatal("focus must remain absolute")
	}
}

func TestActionCaps(t *testing.T) {
	for _, tc := range []struct {
		action string
		want   Caps
	}{
		{"spawn foot", CapAdmin}, {"stash foot", CapAdmin},
		{"spawn-terminal", CapAdmin}, {"quit", CapAdmin}, {"reset-outputs", CapAdmin},
		{"focus-mark a foot", CapAdmin}, {"  focus-mark a foot -e htop ", CapAdmin},
		{"focus-mark a", CapAct}, {"focus-mark a  ", CapAct},
		{"close-window", CapAct}, {"focus-workspace 2", CapAct},
		{"none", 0}, {"unknown-action", CapAct}, {"state", CapAct}, {"shot", CapAct},
	} {
		if got := ActionCaps(tc.action); got != tc.want {
			t.Errorf("ActionCaps(%q) = %v, want %v", tc.action, got, tc.want)
		}
	}
}

func TestActionCapsChain(t *testing.T) {
	need := func(chain string) Caps {
		var c Caps
		for _, a := range SplitActions(chain) {
			c |= ActionCaps(a)
		}
		return c
	}
	if got := need("close-window; spawn foot"); got != CapAct|CapAdmin {
		t.Errorf("mixed chain = %v, want act|admin", got)
	}
	if got := need("focus-mark a; close-window"); got != CapAct {
		t.Errorf("act chain = %v, want act", got)
	}
}
