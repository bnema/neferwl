package core

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/ports"
)

// inputEventKinds classifies every ports.InputEvent: lifecycle kinds report
// seat or device state, the others are input from a person.
var inputEventKinds = map[string]ports.InputEvent{
	"KeyEvent":           ports.KeyEvent{},
	"PointerMotion":      ports.PointerMotion{},
	"PointerButton":      ports.PointerButton{},
	"PointerAxis":        ports.PointerAxis{},
	"SwipeBegin":         ports.SwipeBegin{},
	"SwipeUpdate":        ports.SwipeUpdate{},
	"SwipeEnd":           ports.SwipeEnd{},
	"PinchBegin":         ports.PinchBegin{},
	"PinchUpdate":        ports.PinchUpdate{},
	"PinchEnd":           ports.PinchEnd{},
	"HoldBegin":          ports.HoldBegin{},
	"HoldEnd":            ports.HoldEnd{},
	"SeatChanged":        ports.SeatChanged{},
	"InputDeviceAdded":   ports.InputDeviceAdded{},
	"InputDeviceRemoved": ports.InputDeviceRemoved{},
	"SecurityInput":      ports.SecurityInput{},
}

var lifecycleKinds = []string{"SeatChanged", "InputDeviceAdded", "InputDeviceRemoved"}

// TestInputEventKindsClassified fails when ports gains an InputEvent kind
// nobody classified: a device-state kind (switch, lid, tablet mode) must be
// added to inputLifecycle, or it would signal user input.
func TestInputEventKindsClassified(t *testing.T) {
	dir := filepath.Join("..", "ports")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "inputEvent" || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			if id, ok := fn.Recv.List[0].Type.(*ast.Ident); ok {
				declared = append(declared, id.Name)
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no InputEvent kinds in ports")
	}
	for _, name := range declared {
		ev, ok := inputEventKinds[name]
		if !ok {
			t.Errorf("ports.%s is an unclassified InputEvent: add it to inputEventKinds, and to inputLifecycle if it reports device state", name)
			continue
		}
		if name == "SecurityInput" {
			continue // A wrapper, classified by the event it carries.
		}
		if _, got := inputLifecycle(ev); got != slices.Contains(lifecycleKinds, name) {
			t.Errorf("inputLifecycle(%s) = %v", name, got)
		}
	}
	if len(declared) != len(inputEventKinds) {
		t.Errorf("ports declares %d InputEvent kinds, inputEventKinds lists %d", len(declared), len(inputEventKinds))
	}
}
