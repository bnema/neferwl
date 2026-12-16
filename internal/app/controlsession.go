package app

import (
	"errors"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/control"
	"github.com/bnema/neferwl/internal/adapters/sessiondir"
	"github.com/bnema/neferwl/internal/core"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// errNoGrants: a desktop control socket needs a grants policy. Without one,
// control.Options.Grants would be nil, which grants every client every cap.
var errNoGrants = errors.New("desktop control without a grants policy")

// controlOptionsFor completes base with the grants of the plan's session kind.
// A desktop must carry grants; a headless session never does (nil keeps
// domain.CapsAll, as before).
func controlOptionsFor(plan core.BackendPlan, grants ports.ControlGrants, base control.Options) (control.Options, error) {
	if plan.ControlKind == domain.KindDesktop {
		if grants == nil {
			return control.Options{}, errNoGrants
		}
		base.Grants = grants
		return base, nil
	}
	base.Grants = nil
	return base, nil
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
