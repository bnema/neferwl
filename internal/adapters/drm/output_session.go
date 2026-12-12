package drm

import (
	"time"

	"github.com/bnema/neferwl/internal/ports"
)

// outputSession tracks seat activation and master retries in the output owner.
// Run owns the retry timer and dispatches seat events and timer wakeups.
type outputSession struct {
	enabled   bool
	reacquire masterRetry
}

func (s *outputSession) start(o *Output, r ports.Renderer, active <-chan bool) error {
	// The seat sends its state first; while switched away (e.g. a monitor
	// plugged in on another VT) the modeset waits for the enable.
	s.enabled = true
	select {
	case s.enabled = <-active:
	default:
	}
	// Output images, from the best to the linear fallback (ADR 014).
	// While switched away they are made on the first enable.
	if s.enabled {
		if err := o.showImages(r, imagesDriver, nil); err != nil {
			// Protected preparation and a memory-refused modeset keep the
			// output registered; the loop retries with capped backoff.
			if !o.protected && !o.nomemModeset || !o.commitFailed(err, &s.enabled) {
				return err
			}
		}
		if !o.protected && !o.frame.pendingCommit() {
			o.probeAsync(r)
		}
	}
	return nil
}

func (s *outputSession) disable(o *Output) {
	o.bypassForSeatDisable()
	// No frame may select the pipeline again before the next enable
	// (a modeset), not even a retried one.
	s.reacquire.done()
	s.enabled = false
}

// refuseMaster records an enable refused for lack of DRM master.
func (s *outputSession) refuseMaster(o *Output, err error) {
	if s.reacquire.refused(err, s.enabled, time.Now()) {
		o.log.Warn().Err(err).Str("connector", o.conn.name).Int("attempts", masterRetryLimit).Msg("DRM master not back; output stays off until the next seat change")
	}
}

// setActive applies a seat change or a master retry. skip reports that the
// owner must go on without touching frame state (refused or protected).
func (s *outputSession) setActive(o *Output, commit *outputCommit, on bool) (skip bool, err error) {
	o.observeSecurity()
	if o.protected {
		o.invalidateSecurity()
		s.enabled = on
		if on && o.fbs[0] == 0 {
			if err := o.showImages(commit.renderer, imagesDriver, nil); err != nil {
				if !o.enableFailed(err, &s.enabled) {
					return true, err
				}
				s.refuseMaster(o, err)
				return true, nil
			}
		}
		// With images, prepareSecurity at the top of Run ends or
		// reschedules the retry.
		return true, nil
	}
	// Modeset on every enable: a fast disable+enable can coalesce to one true.
	if on {
		s.enabled = true // this enable may supersede a previous master loss
		var err error
		if o.fbs[0] == 0 {
			err = o.showImages(commit.renderer, imagesDriver, nil)
		} else {
			err = o.modeset()
		}
		if err != nil {
			if !o.enableFailed(err, &s.enabled) {
				return true, err
			}
			s.refuseMaster(o, err)
			return true, nil // epoch retry or wait disabled for master reacquisition
		}
		s.reacquire.done()
		o.observeSecurity()
		if o.protected {
			return true, nil
		}
		o.probeAsync(commit.renderer)
		commit.dirty = commit.haveScene
	}
	s.enabled = on
	o.log.Info().Bool("enabled", on).Msg("output")
	return false, nil
}
