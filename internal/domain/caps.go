package domain

import (
	"errors"
	"fmt"
	"strings"
)

// Caps is a set of permissions, one bit each. The first five bits are the
// control-socket caps; the rest gate privileged Wayland protocols.
type Caps uint16

const (
	// CapRead allows reading compositor state.
	CapRead Caps = 1 << iota
	// CapAct allows running compositor actions.
	CapAct
	// CapInput allows injecting input through the control socket.
	CapInput
	// CapCapture allows capturing output contents.
	CapCapture
	// CapAdmin allows administrative commands such as spawning processes.
	CapAdmin
	// CapKeyboard allows virtual keyboard input.
	CapKeyboard
	// CapPointer allows virtual pointer input.
	CapPointer
	// CapInputMethod allows acting as an input method.
	CapInputMethod
	// CapClipboard allows privileged clipboard access.
	CapClipboard
	// CapWindows allows managing foreign toplevel windows.
	CapWindows
	// CapOutputs allows managing output configuration.
	CapOutputs
)

// CapsAll is the set of the five control-socket caps.
const CapsAll = CapRead | CapAct | CapInput | CapCapture | CapAdmin

// CapsEvery is the set of every defined cap.
const CapsEvery = CapsAll | CapKeyboard | CapPointer | CapInputMethod | CapClipboard | CapWindows | CapOutputs

// capNames lists every cap with its token name and what it lets a program
// do ("wants to ..."), in the fixed display order.
var capNames = [...]struct {
	bit        Caps
	name, desc string
}{
	{CapRead, "read", "read compositor state"},
	{CapAct, "act", "control windows"},
	{CapInput, "input", "inject keyboard and pointer input"},
	{CapCapture, "capture", "capture the screen"},
	{CapAdmin, "admin", "run administrative commands, such as starting programs"},
	{CapKeyboard, "keyboard", "type as a virtual keyboard"},
	{CapPointer, "pointer", "move and click as a virtual pointer"},
	{CapInputMethod, "input-method", "read text around the cursor and intercept keyboard input"},
	{CapClipboard, "clipboard", "read and set the clipboard of every app"},
	{CapWindows, "windows", "list, focus and close windows and switch workspaces"},
	{CapOutputs, "outputs", "change display settings and power"},
}

// ParseCaps parses a comma-separated list of cap names as ParseCapNames
// does, and also rejects input without admin.
func ParseCaps(s string) (Caps, error) {
	caps, err := ParseCapNames(s)
	if err == nil && caps&CapInput != 0 && caps&CapAdmin == 0 {
		return 0, errors.New("cap input requires admin")
	}
	return caps, err
}

// ParseCapNames parses a comma-separated list of cap names. Whitespace
// around names is ignored and duplicates are allowed. It rejects an empty
// list, an empty name and an unknown name, but not input alone: a denial or
// a single line may name it.
func ParseCapNames(s string) (Caps, error) {
	if strings.TrimSpace(s) == "" {
		return 0, errors.New("empty caps")
	}
	var caps Caps
	for token := range strings.SplitSeq(s, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			return 0, fmt.Errorf("empty cap in %q", s)
		}
		bit, ok := LookupCap(token)
		if !ok {
			return 0, fmt.Errorf("unknown cap %q", token)
		}
		caps |= bit
	}
	return caps, nil
}

// LookupCap returns the single cap named name.
func LookupCap(name string) (Caps, bool) {
	for _, c := range capNames {
		if c.name == name {
			return c.bit, true
		}
	}
	return 0, false
}

// CSV returns Names joined by commas, the form ParseCaps reads.
func (c Caps) CSV() string { return strings.Join(c.Names(), ",") }

// Names returns the names of the caps set in c, in the fixed display order.
func (c Caps) Names() []string {
	var names []string
	for _, n := range capNames {
		if c&n.bit != 0 {
			names = append(names, n.name)
		}
	}
	return names
}

// Descriptions says what each cap set in c lets a program do, in the order
// of Names.
func (c Caps) Descriptions() []string {
	var descs []string
	for _, n := range capNames {
		if c&n.bit != 0 {
			descs = append(descs, n.desc)
		}
	}
	return descs
}

// PermissionDenial reports that the client executable Exe was refused the
// single cap Cap. Dev and Ino identify the executable file proven behind the
// client (zero when unknown); a grant offered for the denial must still match
// them when it is written.
type PermissionDenial struct {
	Exe      string
	Dev, Ino uint64
	Cap      Caps
}
