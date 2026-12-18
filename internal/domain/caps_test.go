package domain

import (
	"math/bits"
	"slices"
	"strings"
	"testing"
)

func TestParseCaps(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    Caps
		wantErr string
	}{
		{in: "read", want: CapRead},
		{in: "act", want: CapAct},
		{in: "input,admin", want: CapInput | CapAdmin},
		{in: "capture", want: CapCapture},
		{in: "admin", want: CapAdmin},
		{in: "keyboard", want: CapKeyboard},
		{in: "pointer", want: CapPointer},
		{in: "input-method", want: CapInputMethod},
		{in: "clipboard", want: CapClipboard},
		{in: "windows", want: CapWindows},
		{in: "outputs", want: CapOutputs},
		{in: " read , act ", want: CapRead | CapAct},
		{in: "read,act,read", want: CapRead | CapAct},
		{in: "admin,input", want: CapInput | CapAdmin},
		{in: "", wantErr: "empty"},
		{in: "  ", wantErr: "empty"},
		{in: "read,,act", wantErr: "empty"},
		{in: "read,", wantErr: "empty"},
		{in: ",read", wantErr: "empty"},
		{in: "bogus", wantErr: "unknown"},
		{in: "read,Read", wantErr: "unknown"},
		{in: "*", wantErr: "unknown"},
		{in: "input", wantErr: "input requires admin"},
		{in: "read,input", wantErr: "input requires admin"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseCaps(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseCaps(%q) = %v, %v; want error containing %q", tc.in, got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ParseCaps(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
			}
		})
	}
}

func TestCapsNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps Caps
		want []string
	}{
		{"none", 0, nil},
		{"multi", CapOutputs | CapRead | CapClipboard | CapAdmin, []string{"read", "admin", "clipboard", "outputs"}},
		{"all", CapsAll, []string{"read", "act", "input", "capture", "admin"}},
		{"every", CapsEvery, []string{"read", "act", "input", "capture", "admin", "keyboard", "pointer", "input-method", "clipboard", "windows", "outputs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.caps.Names(); !slices.Equal(got, tc.want) {
				t.Fatalf("Names() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCapsSets(t *testing.T) {
	if bits.OnesCount16(uint16(CapsEvery)) != 11 || len(CapsEvery.Names()) != 11 {
		t.Fatalf("CapsEvery = %b", CapsEvery)
	}
	if CapsAll != CapRead|CapAct|CapInput|CapCapture|CapAdmin || bits.OnesCount16(uint16(CapsAll)) != 5 {
		t.Fatalf("CapsAll = %b", CapsAll)
	}
	// Every name of CapsEvery parses back to the whole set.
	if got, err := ParseCaps(strings.Join(CapsEvery.Names(), ",")); err != nil || got != CapsEvery {
		t.Fatalf("round trip = %b, %v", got, err)
	}
}
