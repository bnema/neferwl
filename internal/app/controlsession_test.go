package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/control"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/adapters/sessiondir"
	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// The desktop wiring must never give the control server nil permissions,
// which would grant every client every cap; headless keeps nil. Both report
// their refusals on the session's denial channel.
func TestControlOptionsForGrants(t *testing.T) {
	path := writePermissions(t, permissionLine("/usr/bin/neferwl", domain.CapRead|domain.CapAct))
	store := permissions.NewStoreOwnedBy(path, uint32(os.Getuid()), clock.System{}, zerowrap.Default())
	if store.Policy() == nil {
		t.Fatal("permissions file not loaded")
	}
	denials := make(chan domain.PermissionDenial, 16)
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
		// Even handed the store, a headless session keeps CapsAll.
		{"headless given grants", domain.BackendHeadless, domain.ProfileEphemeral, true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := core.PlanBackend(tc.backend, tc.profile, core.PlanOverrides{})
			var in ports.Permissions
			if tc.grants {
				in = store
			}
			got, err := controlOptionsFor(plan, in, denials, control.Options{FramesDir: "/x"})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if (got.Permissions != nil) != tc.wantGrant {
				t.Fatalf("Permissions set = %v, want %v", got.Permissions != nil, tc.wantGrant)
			}
			if tc.wantGrant && got.Permissions != ports.Permissions(store) {
				t.Fatalf("Permissions = %v, want the session store", got.Permissions)
			}
			if got.Denials != (chan<- domain.PermissionDenial)(denials) {
				t.Fatal("Denials is not the session's denial channel")
			}
			if got.FramesDir != "/x" {
				t.Fatalf("base options lost: %+v", got)
			}
			if plan.ControlKind == domain.KindDesktop && got.Permissions == nil {
				t.Fatal("desktop control with nil permissions")
			}
		})
	}
}

// Headless denials are logged at Debug with the executable and cap name.
func TestLogDenials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &out}).WithField("component", "permissions")
		denials := make(chan domain.PermissionDenial, 16)
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			logDenials(ctx, denials, log)
		}()
		denials <- domain.PermissionDenial{Exe: "/usr/bin/tool", Cap: domain.CapAct}
		synctest.Wait()
		got := out.String()
		for _, want := range []string{`"level":"debug"`, `"message":"permission denial queued"`, `"exe":"/usr/bin/tool"`, `"cap":"act"`, `"component":"permissions"`} {
			if !strings.Contains(got, want) {
				t.Errorf("log lacks %s: %s", want, got)
			}
		}
		cancel()
		<-stopped
	})
}

func testWiringLog(out *lockedBuffer) zerowrap.Logger {
	return zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: out}).WithField("component", "app")
}

func TestCreateRegistryDesktop(t *testing.T) {
	runtime := t.TempDir()
	desktop := core.PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, core.PlanOverrides{})
	var out lockedBuffer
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
	var out lockedBuffer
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

// The desktop keeps its state file and hands its children no control target:
// `neferwl state` from a desktop child must read the state file as before.
func TestDesktopStateAndChildEnv(t *testing.T) {
	desktop := core.PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, core.PlanOverrides{})
	eph := core.PlanBackend(domain.BackendHeadless, domain.ProfileEphemeral, core.PlanOverrides{})
	pers := core.PlanBackend(domain.BackendHeadless, domain.ProfilePersistent, core.PlanOverrides{})
	failed := errors.New("no runtime dir")
	for _, tc := range []struct {
		name     string
		plan     core.BackendPlan
		registry string
		wantPath string
		wantErr  error
		wantEnv  []string
	}{
		{"desktop", desktop, "/run/user/1/neferwl/sessions/desktop", "/run/user/1/neferwl/wayland-0.json", nil, nil},
		{"desktop, default path failed", desktop, "/run/user/1/neferwl/sessions/desktop", "", failed, nil},
		{"headless ephemeral", eph, "/run/user/1/neferwl/sessions/a", "/run/user/1/neferwl/sessions/a/state.json", nil, []string{"NEFERWL_CONTROL=/c.sock", "NEFERWL_SESSION=a"}},
		{"headless persistent", pers, "/run/user/1/neferwl/sessions/b", "/run/user/1/neferwl/sessions/b/state.json", nil, []string{"NEFERWL_CONTROL=/c.sock", "NEFERWL_SESSION=a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := "/run/user/1/neferwl/wayland-0.json"
			var defErr error
			if tc.wantErr != nil {
				def, defErr = "", tc.wantErr
			}
			got, err := stateFilePath(tc.plan, tc.registry, def, defErr)
			if got != tc.wantPath || !errors.Is(err, tc.wantErr) {
				t.Fatalf("state = %q, %v; want %q, %v", got, err, tc.wantPath, tc.wantErr)
			}
			env := append(childControlEnv(tc.plan, "/c.sock", ""), childControlEnv(tc.plan, "", "a")...)
			if strings.Join(env, " ") != strings.Join(tc.wantEnv, " ") {
				t.Fatalf("env = %v, want %v", env, tc.wantEnv)
			}
			for _, e := range env {
				if tc.plan.ControlKind == domain.KindDesktop {
					t.Fatalf("desktop child env has %s", e)
				}
			}
		})
	}
	// Without a registry the default path is used, whatever the plan.
	if got, err := stateFilePath(eph, "", "/d.json", nil); err != nil || got != "/d.json" {
		t.Fatal(got, err)
	}
}

// A headless session cannot take the desktop's name.
func TestCreateRegistryReservesDesktopID(t *testing.T) {
	runtime := t.TempDir()
	var out lockedBuffer
	log := testWiringLog(&out)
	for _, profile := range []domain.Profile{domain.ProfileEphemeral, domain.ProfilePersistent} {
		plan := core.PlanBackend(domain.BackendHeadless, profile, core.PlanOverrides{})
		dir, err := createRegistry(plan, runtime, domain.DesktopSessionID, log)
		if !errors.Is(err, errReservedID) || dir != nil {
			t.Fatalf("%s: %v %v", profile, dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(sessiondir.Root(runtime), domain.DesktopSessionID)); !os.IsNotExist(err) {
		t.Fatalf("the reserved id was created: %v", err)
	}
	// The desktop itself still registers under it.
	desktop := core.PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, core.PlanOverrides{})
	dir, err := createRegistry(desktop, runtime, "", log)
	if err != nil || dir == nil || dir.Meta().ID != domain.DesktopSessionID {
		t.Fatalf("%v %v", dir, err)
	}
	_ = dir.Close()
}

func TestControlEnabled(t *testing.T) {
	drm := core.PlanBackend(domain.BackendDRM, domain.ProfileEphemeral, core.PlanOverrides{})
	headless := core.PlanBackend(domain.BackendHeadless, domain.ProfileEphemeral, core.PlanOverrides{})
	var on, off domain.Config
	on.Control.Desktop = true
	for _, tc := range []struct {
		name string
		plan core.BackendPlan
		cfg  domain.Config
		want bool
	}{
		{"drm off", drm, off, false},
		{"drm on", drm, on, true},
		{"headless off", headless, off, true},
		{"headless on", headless, on, true},
	} {
		if got := controlEnabled(tc.plan, tc.cfg); got != tc.want {
			t.Errorf("%s: controlEnabled = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !drm.Control || drm.ControlKind != domain.KindDesktop {
		t.Fatalf("the plan stays a desktop with control: %+v", drm)
	}
}

// The desktop journals each denial, passes it on to the prompter, and
// removes the journal when it stops; a full prompter queue drops only the
// prompt.
func TestJournalDenials(t *testing.T) {
	path := permissions.DenialsPath(t.TempDir())
	// A list a previous session left goes at start.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("1 9 keyboard /usr/bin/old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		in := make(chan domain.PermissionDenial)
		out := make(chan domain.PermissionDenial, 1)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			journalDenials(t.Context(), in, out, permissions.NewDenialJournal(path), zerowrap.Default())
		}()
		synctest.Wait()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("stale list kept at start: %v", err)
		}
		in <- domain.PermissionDenial{Exe: "/usr/bin/a", Dev: 1, Ino: 2, Cap: domain.CapKeyboard}
		in <- domain.PermissionDenial{Exe: "/usr/bin/b", Dev: 1, Ino: 3, Cap: domain.CapClipboard}
		synctest.Wait()
		if d := <-out; d.Exe != "/usr/bin/a" {
			t.Fatalf("prompter got %v", d)
		}
		got, err := permissions.ReadDenials(path)
		if err != nil || len(got) != 2 {
			t.Fatalf("journal %v, %v", got, err)
		}
		close(in)
		<-stopped
		if _, ok := <-out; ok {
			t.Fatal("prompter channel left open")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("journal kept after stop: %v", err)
		}
	})
}

func TestLogDenialsStopsOnClosedChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		denials := make(chan domain.PermissionDenial)
		stopped := make(chan struct{})
		var logged bytes.Buffer
		go func() {
			defer close(stopped)
			logDenials(ctx, denials, zerowrap.New(zerowrap.Config{Level: "debug", Output: &logged}).WithField("component", "permissions"))
		}()
		close(denials)
		<-stopped
		if logged.Len() != 0 {
			t.Errorf("logger emitted a denial after the channel closed: %s", logged.String())
		}
	})
}
