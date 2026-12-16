package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/control"
	"github.com/bnema/neferwl/internal/adapters/sessiondir"
	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
)

// lockedBuf is a locked bytes.Buffer, a real io.Writer.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The desktop wiring must never give the control server nil grants, which
// would grant every client every cap; headless keeps nil.
func TestControlOptionsForGrants(t *testing.T) {
	grants := portsmocks.NewMockControlGrants(t)
	for _, tc := range []struct {
		name      string
		backend   domain.Backend
		profile   domain.Profile
		grants    bool
		wantGrant bool
		wantErr   error
	}{
		{"drm ephemeral profile", domain.BackendDRM, domain.ProfileEphemeral, true, true, nil},
		{"drm persistent profile", domain.BackendDRM, domain.ProfilePersistent, true, true, nil},
		{"drm without grants", domain.BackendDRM, domain.ProfileEphemeral, false, false, errNoGrants},
		{"headless ephemeral", domain.BackendHeadless, domain.ProfileEphemeral, false, false, nil},
		{"headless persistent", domain.BackendHeadless, domain.ProfilePersistent, false, false, nil},
		// Even handed grants, a headless session keeps CapsAll.
		{"headless given grants", domain.BackendHeadless, domain.ProfileEphemeral, true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := core.PlanBackend(tc.backend, tc.profile, core.PlanOverrides{})
			var in = func() *portsmocks.MockControlGrants {
				if tc.grants {
					return grants
				}
				return nil
			}()
			var got control.Options
			var err error
			if in == nil {
				got, err = controlOptionsFor(plan, nil, control.Options{FramesDir: "/x"})
			} else {
				got, err = controlOptionsFor(plan, in, control.Options{FramesDir: "/x"})
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if (got.Grants != nil) != tc.wantGrant {
				t.Fatalf("Grants set = %v, want %v", got.Grants != nil, tc.wantGrant)
			}
			if got.FramesDir != "/x" {
				t.Fatalf("base options lost: %+v", got)
			}
			if plan.ControlKind == domain.KindDesktop && got.Grants == nil {
				t.Fatal("desktop control with nil grants")
			}
		})
	}
}

func testWiringLog(out *lockedBuf) zerowrap.Logger {
	return zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: out}).WithField("component", "app")
}

func TestCreateRegistryDesktop(t *testing.T) {
	runtime := t.TempDir()
	desktop := core.PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, core.PlanOverrides{})
	var out lockedBuf
	log := testWiringLog(&out)

	// A desktop registers as "desktop", whatever id was asked.
	first, err := createRegistry(desktop, runtime, "other", log)
	if err != nil || first == nil || first.Meta().ID != domain.DesktopSessionID {
		t.Fatalf("first = %v, %v", first, err)
	}
	if _, err := os.Stat(filepath.Join(sessiondir.Root(runtime), "desktop")); err != nil {
		t.Fatal(err)
	}
	if err := first.WriteMeta(sessiondir.Meta{ID: "desktop", Kind: metaKind(desktop), PID: os.Getpid(), Control: "/c"}); err != nil {
		t.Fatal(err)
	}

	// A second DRM instance finds the id held by a live lock: control is
	// skipped, nothing is taken over, and it is no error.
	second, err := createRegistry(desktop, runtime, "", log)
	if err != nil || second != nil {
		t.Fatalf("second = %v, %v; want nil, nil", second, err)
	}
	if log := out.String(); !strings.Contains(log, "another desktop session is live") || !strings.Contains(log, `"level":"warn"`) {
		t.Fatalf("log = %s", log)
	}
	metas, err := sessiondir.List(runtime)
	if err != nil || len(metas) != 1 || metas[0].ID != "desktop" || metas[0].PID != os.Getpid() || metas[0].Kind != "desktop" {
		t.Fatalf("the live session was disturbed: %+v %v", metas, err)
	}
	if _, err := os.Stat(first.Path()); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// Once the first one has gone, the id is free again.
	third, err := createRegistry(desktop, runtime, "", log)
	if err != nil || third == nil {
		t.Fatalf("third = %v, %v", third, err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRegistryHeadlessUnchanged(t *testing.T) {
	runtime := t.TempDir()
	var out lockedBuf
	log := testWiringLog(&out)
	eph := core.PlanBackend(domain.BackendHeadless, domain.ProfileEphemeral, core.PlanOverrides{})
	named, err := createRegistry(eph, runtime, "mine", log)
	if err != nil || named == nil || named.Meta().ID != "mine" {
		t.Fatalf("%v %v", named, err)
	}
	defer func() { _ = named.Close() }()
	generated, err := createRegistry(eph, runtime, "", log)
	if err != nil || generated == nil || generated.Meta().ID == "" || generated.Meta().ID == domain.DesktopSessionID {
		t.Fatalf("%v %v", generated, err)
	}
	defer func() { _ = generated.Close() }()
	// A live headless id is still an error for the caller, as before.
	if dup, err := createRegistry(eph, runtime, "mine", log); err == nil || dup != nil || !errors.Is(err, sessiondir.ErrLive) {
		t.Fatalf("duplicate = %v, %v", dup, err)
	}
	if metaKind(eph) != "" || metaKind(core.PlanBackend(domain.BackendHeadless, domain.ProfilePersistent, core.PlanOverrides{})) != "" {
		t.Fatal("headless meta has a kind")
	}
	if metaKind(core.PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, core.PlanOverrides{})) != "desktop" {
		t.Fatal("desktop meta kind")
	}
}
