package domain

import "testing"

func TestSessionKindString(t *testing.T) {
	for k, want := range map[SessionKind]string{
		KindEphemeral: "ephemeral", KindPersistent: "persistent",
		KindDesktop: "desktop", SessionKind(99): "unknown",
	} {
		if got := k.String(); got != want {
			t.Errorf("%d = %q, want %q", k, got, want)
		}
	}
	if DesktopSessionID != "desktop" {
		t.Fatal("DesktopSessionID")
	}
}
