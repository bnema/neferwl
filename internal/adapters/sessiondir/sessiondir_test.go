package sessiondir

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/domain"
)

func TestRegistry(t *testing.T) {
	runtime := t.TempDir()
	for _, id := range []string{"b", "a"} {
		d, err := Create(runtime, id)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		meta := Meta{ID: id, Control: d.Path() + "/control.sock", PID: os.Getpid(), Created: time.Now()}
		if err := d.WriteMeta(meta); err != nil {
			t.Fatal(err)
		}
		if d.Meta() != meta {
			t.Fatal(d.Meta())
		}
		if _, err := Create(runtime, id); err == nil {
			t.Fatal("duplicate live id accepted")
		}
		st, err := os.Stat(d.Path())
		if err != nil || st.Mode().Perm() != 0700 {
			t.Fatal(st, err)
		}
	}
	metas, err := List(runtime)
	if err != nil || len(metas) != 2 || metas[0].ID != "a" || metas[1].ID != "b" {
		t.Fatal(metas, err)
	}
	stale := filepath.Join(Root(runtime), "stale")
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "old"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	d, err := Create(runtime, "stale")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stale, "old")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	// Simulate process exit: release the lifetime lock without cleanup.
	if err := unlock(d.lock); err != nil {
		t.Fatal(err)
	}
	d.lock = nil
	if _, err := List(runtime); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	d, err = Create(runtime, "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.Path()); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
func TestIDs(t *testing.T) {
	for _, id := range []string{"", "-a", "A", "../a", "a/b", "a_b", "abcdefghijklmnopqrstuvwxyz1234567"} {
		if ValidID(id) {
			t.Fatal(id)
		}
		if _, err := Create(t.TempDir(), id); err == nil {
			t.Fatal(id)
		}
	}
	for _, id := range []string{"a", "0", "a-b", "abcdefghijklmnopqrstuvwxyz123456", NewID()} {
		if !ValidID(id) {
			t.Fatal(id)
		}
	}
	if _, err := Create("", "a"); err == nil {
		t.Fatal("empty runtime accepted")
	}
}

// Close removes the directory under the registry lock; the id is then free
// for a new Create, and the registry lock was released.
func TestCloseThenRecreate(t *testing.T) {
	runtime := t.TempDir()
	for range 2 {
		d, err := Create(runtime, "again")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(d.Path()); !os.IsNotExist(err) {
			t.Fatalf("directory kept: %v", err)
		}
	}
	registry, err := registryLock(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := unlock(registry); err != nil {
		t.Fatal(err)
	}
}

func TestMetaKindRoundTrip(t *testing.T) {
	runtime := t.TempDir()
	for _, tc := range []struct {
		id, kind, profile string
		want              domain.SessionKind
		wantKey           bool
	}{
		{"desktop", "desktop", "", domain.KindDesktop, true},
		{"eph", "", "ephemeral", domain.KindEphemeral, false},
		{"pers", "", "persistent", domain.KindPersistent, false},
	} {
		d, err := Create(runtime, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		meta := Meta{ID: tc.id, Kind: tc.kind, Profile: tc.profile, PID: os.Getpid(), Created: time.Now().UTC()}
		if err := d.WriteMeta(meta); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(d.Path(), "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(raw, &keys); err != nil {
			t.Fatal(err)
		}
		if _, has := keys["kind"]; has != tc.wantKey {
			t.Errorf("%s: kind key present = %v, want %v (%s)", tc.id, has, tc.wantKey, raw)
		}
	}
	metas, err := List(runtime)
	if err != nil || len(metas) != 3 {
		t.Fatal(metas, err)
	}
	for _, m := range metas {
		want := map[string]domain.SessionKind{"desktop": domain.KindDesktop, "eph": domain.KindEphemeral, "pers": domain.KindPersistent}[m.ID]
		if m.SessionKind() != want {
			t.Errorf("%s: kind %v, want %v", m.ID, m.SessionKind(), want)
		}
	}
}

// A meta written before the kind field existed reads as a headless session,
// and a meta with an unknown kind is never a desktop.
func TestMetaWithoutKindIsHeadless(t *testing.T) {
	runtime := t.TempDir()
	d, err := Create(runtime, "old")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	old := `{"id":"old","wayland":"wayland-old","display":"","control":"/c","state":"/s","profile":"persistent","pid":1,"created":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(d.Path(), "meta.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	metas, err := List(runtime)
	if err != nil || len(metas) != 1 || metas[0].Kind != "" || metas[0].SessionKind() != domain.KindPersistent {
		t.Fatalf("%+v %v", metas, err)
	}
	if (Meta{Profile: "ephemeral"}).SessionKind() != domain.KindEphemeral || (Meta{}).SessionKind() != domain.KindEphemeral || (Meta{Kind: "bogus", Profile: "ephemeral"}).SessionKind() != domain.KindEphemeral {
		t.Fatal("headless fallback")
	}
}

func TestMetaByDisplay(t *testing.T) {
	for meta, want := range map[Meta]bool{
		{ID: "desktop", Kind: "desktop"}: false,
		{ID: "x", Kind: "desktop"}:       false,
		{ID: "a", Profile: "ephemeral"}:  true,
		{ID: "b", Profile: "persistent"}: true,
		{ID: "old"}:                      true,
		{ID: "c", Kind: "bogus"}:         true,
	} {
		if got := meta.ByDisplay(); got != want {
			t.Errorf("%+v: ByDisplay = %v, want %v", meta, got, want)
		}
	}
}
