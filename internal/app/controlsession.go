package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/control"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/adapters/sessiondir"
	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// errReservedID: only the DRM desktop registers as "desktop"; a headless
// session must not squat the name the desktop target resolves to.
var errReservedID = errors.New("session id \"desktop\" is reserved for the desktop session")

// errNoGrants: a desktop control socket needs a permissions policy. Without
// one, control.Options.Permissions would be nil, which grants every client
// every cap.
var errNoGrants = errors.New("desktop control without a permissions policy")

// controlOptionsFor completes base with the permissions of the plan's session
// kind and the channel refusals are reported on. A desktop must carry
// permissions; a headless session never does (nil keeps domain.CapsAll, as
// before).
func controlOptionsFor(plan core.BackendPlan, perms ports.Permissions, denials chan<- domain.PermissionDenial, base control.Options) (control.Options, error) {
	base.Denials = denials
	if plan.ControlKind == domain.KindDesktop {
		if perms == nil {
			return control.Options{}, errNoGrants
		}
		base.Permissions = perms
		return base, nil
	}
	base.Permissions = nil
	return base, nil
}

// logDenials logs refusals in headless sessions until the channel closes or
// ctx is done. Desktop sessions use the permission prompter instead.
func logDenials(ctx context.Context, denials <-chan domain.PermissionDenial, log zerowrap.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-denials:
			if !ok {
				return
			}
			log.Debug().Str("exe", d.Exe).Str("cap", strings.Join(d.Cap.Names(), ",")).Msg("permission denial queued")
		}
	}
}

// journalDenials records each denial in journal, for `neferwl permission
// denied`, then passes it to out; it closes out when in closes or ctx is
// done. A full out drops the denial for the prompter only: the journal keeps
// it. A nil journal (no runtime directory) records nothing.
func journalDenials(ctx context.Context, in <-chan domain.PermissionDenial, out chan<- domain.PermissionDenial, journal *permissions.DenialJournal, log zerowrap.Logger) {
	defer close(out)
	defer func() {
		if journal == nil {
			return
		}
		if err := journal.Remove(); err != nil {
			log.Warn().Err(err).Msg("remove denied programs file")
		}
	}()
	if journal != nil {
		// A previous session that did not stop cleanly may have left its list.
		if err := journal.Remove(); err != nil {
			log.Warn().Err(err).Msg("remove stale denied programs file; denials are not recorded")
			journal = nil
		}
	}
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-in:
			if !ok {
				return
			}
			if journal != nil {
				if err := journal.Record(d); err != nil && !failed {
					failed = true // logged once
					log.Warn().Err(err).Msg("record denied program")
				}
			}
			select {
			case out <- d:
			default:
			}
		}
	}
}

// controlEnabled reports whether the session serves a control socket. A DRM
// desktop needs the user's opt-in (control.desktop); every other session
// always has control when its plan does.
func controlEnabled(plan core.BackendPlan, cfg domain.Config) bool {
	if plan.ControlKind == domain.KindDesktop {
		return plan.Control && cfg.Control.Desktop
	}
	return plan.Control
}

// createRegistry registers the session in runtimeDir. A desktop registers
// under DesktopSessionID whatever id was asked, and a desktop that cannot
// (a live process holds the id: a second DRM instance) is logged and returns
// a nil registry, so the session runs without control: a live session is
// never taken over. A headless session registers under its id or a new one,
// and any failure is the caller's.
func createRegistry(plan core.BackendPlan, runtimeDir, id string, log zerowrap.Logger) (*sessiondir.Dir, error) {
	if plan.ControlKind == domain.KindDesktop {
		dir, err := sessiondir.Create(runtimeDir, domain.DesktopSessionID)
		if err != nil {
			e := log.Warn().Err(err).Str("session", domain.DesktopSessionID)
			if errors.Is(err, sessiondir.ErrLive) {
				e.Msg("another desktop session is live: serving no control socket")
			} else {
				e.Msg("desktop session registry failed: serving no control socket")
			}
			return nil, nil
		}
		return dir, nil
	}
	if id == domain.DesktopSessionID {
		return nil, errReservedID
	}
	if id == "" {
		id = sessiondir.NewID()
	}
	return sessiondir.Create(runtimeDir, id)
}

// metaKind is the kind written in the session metadata: only a desktop has one.
func metaKind(plan core.BackendPlan) string {
	if plan.ControlKind == domain.KindDesktop {
		return domain.KindDesktop.String()
	}
	return ""
}

// stateFilePath is where the session writes its state file. A headless
// session keeps it in its registry directory; the desktop keeps the path
// statefile.Path gives (def, defErr), as it did before it was registered, for
// the scripts and bars that read it.
func stateFilePath(plan core.BackendPlan, registryPath, def string, defErr error) (string, error) {
	if registryPath != "" && plan.ControlKind != domain.KindDesktop {
		return filepath.Join(registryPath, "state.json"), nil
	}
	return def, defErr
}

// childControlEnv is what the session adds to its children's environment so
// that `neferwl` finds it. The desktop adds nothing: its children reach it only
// by `-s desktop`, never by inheriting a target they may not be granted.
func childControlEnv(plan core.BackendPlan, controlPath, sessionID string) []string {
	if plan.ControlKind == domain.KindDesktop {
		return nil
	}
	var env []string
	if controlPath != "" {
		env = append(env, "NEFERWL_CONTROL="+controlPath)
	}
	if sessionID != "" {
		env = append(env, "NEFERWL_SESSION="+sessionID)
	}
	return env
}
