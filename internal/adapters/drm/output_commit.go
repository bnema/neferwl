package drm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/bnema/neferwl/internal/adapters/outputkit/capture"
	"github.com/bnema/neferwl/internal/adapters/outputkit/surfaces"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// outputCommit is local to Run. Events update its scene state; commitOutput
// decides whether to apply a power, state, or frame commit after dispatch.
type outputCommit struct {
	renderer ports.Renderer
	drawn    map[domain.WindowID]domain.SurfaceContent
	requests *capture.Requests
	pipeline *capture.Pipeline

	scene            domain.Scene
	haveScene, dirty bool
	gate             surfaces.RouteGate
	frame            int
}

func (o *Output) commitOutput(ctx context.Context, c *outputCommit, seen map[domain.WindowID]uint64, enabled *bool, stateDirty bool) error {
	// A frame wanted while the previous one is in flight is due at
	// that flip: accountFlip never counts it before.
	if c.dirty && c.haveScene && o.wantedAt == 0 {
		o.wantedAt = monotonic()
	}
	o.observeSecurity()
	if c.haveScene && !o.sceneCurrent(c.scene) {
		return nil
	}
	if o.protected && o.wantOff != o.off {
		o.invalidateSecurity()
	}
	if o.protected && !o.securityPrepared {
		return nil
	}
	if c.requests.Len() > 0 && (o.protected || !*enabled || o.off || o.wantOff) {
		c.requests.FailPending(capture.ErrOutputOff)
	}
	if !*enabled || o.frame.pendingCommit() {
		return nil
	}
	if ready, err := o.commitPower(c, enabled); !ready || err != nil {
		return err
	}
	// A scene that needs a route generation's contents waits for them
	// (at most routeWait); state commits are not gated.
	now := time.Now()
	_, gated := c.gate.WaitForFrame(now, c.dirty && c.haveScene, o.protected || c.scene.Security.Protected, nil)
	if !gated && c.dirty && c.haveScene && c.gate.ShouldWarn(now) {
		o.log.Warn().Str("connector", o.conn.name).Uint64("need", c.scene.Routes).Dur("waited", c.gate.Waited(now)).Msg("route wait expired: rendering without the routed contents")
	}
	if !c.dirty || !c.haveScene || gated {
		if stateDirty && !o.protected {
			return o.commitStateOnly(c, enabled)
		}
		return nil
	}
	return o.commitScene(ctx, c, seen, enabled)
}

// commitPower reports whether the output can proceed to a state or frame
// commit. A handled refusal leaves the owner loop to retry.
func (o *Output) commitPower(c *outputCommit, enabled *bool) (bool, error) {
	// Output power: off waits for no commit in flight; on is a modeset
	// and a full frame.
	if o.wantOff != o.off || o.nomemModeset {
		var err error
		if o.wantOff {
			err = o.powerOff()
		} else if err = o.modeset(); err == nil {
			c.dirty = true
			if !o.protected {
				o.probeAsync(c.renderer) // skipped while it started off
			}
		}
		if err != nil {
			if !o.commitFailed(err, enabled) {
				return false, err
			}
			return false, nil
		}
	}
	return !o.off, nil
}

func (o *Output) commitStateOnly(c *outputCommit, enabled *bool) error {
	err := o.commitState(o.stateVRR())
	switch {
	case err == nil, errors.Is(err, errSecurityScene):
		return nil
	case errors.Is(err, errOverlayDropped):
		c.dirty = c.haveScene
	case !o.commitFailed(err, enabled):
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (o *Output) commitScene(ctx context.Context, c *outputCommit, seen map[domain.WindowID]uint64, enabled *bool) error {
	if !o.flipGapUntil.IsZero() {
		if time.Now().Before(o.flipGapUntil) {
			return nil // gapDue commits it
		}
		o.flipGapUntil = time.Time{}
	}
	if !o.sceneCurrent(c.scene) {
		return nil
	}
	start := time.Now()
	direct, err := o.submitFrame(ctx, c.renderer, c.scene, c.drawn, seen, c.requests.List, c.pipeline)
	var fatal renderError
	if errors.As(err, &fatal) || errors.Is(err, errSecurityScene) {
		// A failed render or epoch rejection did not hand these requests
		// to the worker; held ones go too: their frame is gone.
		c.requests.FailPending(err)
	}
	// Requests still waiting for their indicator stay; the rest is gone.
	c.requests.List = capture.Waiting(c.requests.List, c.scene)
	if errors.As(err, &fatal) {
		return err
	}
	if err != nil {
		if errors.Is(err, errSecurityScene) {
			return nil
		}
		if errors.Is(err, errOverlayDropped) {
			c.dirty = true
			return nil
		}
		if !o.commitFailed(err, enabled) {
			return fmt.Errorf("page flip: %w", err)
		}
		return nil // dirty stays true
	}
	c.dirty = false
	c.frame++
	if !o.traceFlips {
		return nil
	}
	o.log.Debug().Int("frame", c.frame).Uint64("seq", c.scene.Seq).Int("windows", len(c.scene.Windows)).Bool("direct", direct).Dur("took", time.Since(start)).Msg("frame")
	return nil
}

// commitFrame flips fb in one commit with the cursor and VRR. An async
// commit carries only the primary plane (kernel rule): a frame that must
// also move the cursor or change VRR flips at vblank. fence is the
// frame's GPU fence (nil: none); the caller keeps and closes it.
func (o *Output) commitFrame(fb uint32, fence *os.File, async bool, vrr bool, f pendingFrame) error {
	return o.commitWithRect(fb, fence, async, vrr, f, overlayWin{}, fullPlaneRect(o.Width(), o.Height()), colorUse{})
}

// commitWith is commitFrame with ov on the overlay plane (zero: off). The
// primary plane shows a composed image: Bypass.
func (o *Output) commitWith(fb uint32, fence *os.File, async bool, vrr bool, f pendingFrame, ov overlayWin) error {
	return o.commitWithRect(fb, fence, async, vrr, f, ov, fullPlaneRect(o.Width(), o.Height()), colorUse{})
}

// commitWithRect commits fb on the primary plane at rect, with ov on the
// overlay, and the planes' colour pipelines as pc (primary) and ov.color
// (overlay) say. A frame that changes a plane's colour state is never async:
// only FB_ID may change in an async commit.
func (o *Output) commitWithRect(fb uint32, fence *os.File, async bool, vrr bool, f pendingFrame, ov overlayWin, rect planeRect, pc colorUse) error {
	// Where fences are waited for on the CPU, once per commit and before
	// any state is read: the retries below go through commitRect. The
	// fence is our own render's, or a client's that already signalled
	// (clientFenceReady).
	o.waitFences(fence)
	return o.commitRect(fb, fence, async, vrr, f, ov, rect, pc)
}

// commitRect is commitWithRect once the fence was waited for; its retries
// call it again, without waiting again.
func (o *Output) commitRect(fb uint32, fence *os.File, async bool, vrr bool, f pendingFrame, ov overlayWin, rect planeRect, pc colorUse) error {
	o.observeSecurity()
	if o.Security != nil && (f.security != o.securityState || o.protected && !o.securityPrepared) {
		return errSecurityScene
	}
	cur := cursorState{}
	if o.cursor != nil && !o.protected {
		cur = o.cursor.desired()
	}
	if o.protected {
		async, vrr, ov, pc = false, false, overlayWin{}, colorUse{}
	}
	if async && (vrr != o.vrrOn || o.cursor != nil && cur != o.cursor.applied || fence != nil && !o.asyncFence || ov.buf != o.overlayOn || rect != o.planeRect || o.contentWanted != o.contentValue || o.colorStaleFor(pc, ov)) {
		async = false
	}
	req := &o.frameReq
	req.reset()
	flags := uint32(atomicNonblock | flipEventFlag)
	if async {
		flags |= flipAsyncFlag
		req.set(o.primary.id, o.primary.prop("FB_ID"), uint64(fb))
	} else {
		o.primaryRectProps(req, fb, rect)
		o.primaryColorProps(req, pc.mode)
		req.set(o.crtc, o.vrrProp, boolValue(vrr))
		if o.cursor != nil {
			o.cursor.props(req, o.crtc, cur)
		}
		if ov.buf != 0 || o.overlayOn != 0 {
			o.overlayProps(req, ov)
		} else {
			o.overlayColorProps(req, ov.color.mode)
		}
	}
	o.contentProps(req)
	o.fenceProp(req, o.primary, fence)
	// Admission linearizes at this last defensive snapshot. An already
	// admitted native ioctl can complete, but precedes the black proof.
	o.observeSecurity()
	if o.Security != nil && (f.security != o.securityState || o.protected && !o.securityPrepared) {
		return errSecurityScene
	}
	// The kernel takes its own reference on the fence.
	if err := o.k.commit(req, flags, o.frame.userData(userFrame)); err != nil {
		// The pipeline first: with it in the frame, its refusal must not
		// be taken for the cursor's, which would turn the hardware cursor
		// off for good. colorRefused tests the frame with Bypass and the
		// cursor as it is, so a real cursor refusal still reaches below.
		if !async && errors.Is(err, unix.EINVAL) && o.colorRefused(err, fb, fence, vrr, cur, ov, rect, pc) {
			return errColorRefused
		}
		if !async && cur.on && errors.Is(err, unix.EINVAL) && o.cursorRefused() {
			return o.commitRect(fb, fence, false, vrr, f, ov, rect, pc)
		}
		// The same frame without the connector hint tells whether the hint
		// is the cause.
		if o.contentProp != 0 && o.contentWanted != o.contentValue && errors.Is(err, unix.EINVAL) && o.frameTest(fb, fence, vrr, cur, ov, rect, pc, false) {
			o.log.Warn().Err(err).Msg("content type refused; disabled")
			o.contentProp = 0
			return o.commitRect(fb, fence, false, vrr, f, ov, rect, pc)
		}
		if !async && vrr && !o.vrrOn && errors.Is(err, unix.EINVAL) {
			// Retry without turning VRR on: if that passes, the driver
			// refuses VRR on this output. The overlay stays: the composed
			// image left its window out.
			if o.commitRect(fb, fence, false, false, f, ov, rect, pc) == nil {
				o.log.Warn().Err(err).Str("connector", o.conn.name).Msg("vrr refused; disabled")
				o.vrrProp = 0
				return nil
			}
		}
		if o.protected && errors.Is(err, unix.ENOMEM) {
			o.invalidateSecurity()
			return protectedCommitError{err}
		}
		return err
	}
	if !async {
		if o.vrrOn != vrr {
			o.log.Info().Bool("vrr", vrr).Str("connector", o.conn.name).Msg("vrr")
		}
		o.setVRR(vrr)
	}
	if o.cursor != nil {
		// An async commit leaves the cursor plane as applied.
		o.cursor.committed(cur)
	}
	if !async {
		o.overlayOn = ov.buf
		o.colorCommitted(pc, ov)
	}
	o.contentValue = o.contentWanted
	o.planeRect = rect
	o.lastFrame, o.cursorHeld = time.Now(), false
	// The frame carries every deferred state change.
	if !o.stateAt.IsZero() {
		o.flipStats.stateCarried++
	}
	o.stateAt = time.Time{}
	f.frame, f.async = true, async
	f.variableRate, f.refresh = o.vrrOn, o.nominalPeriod()
	f.scanoutReason, f.overlayReason = o.reason, o.overlayReason
	f.wantedAt, o.wantedAt = o.wantedAt, 0
	f.gapEnd, o.flipGapAt = o.flipGapAt, 0
	if f.takesFence {
		if fence != nil {
			f.fences = append(f.fences, fence)
		}
		if acquired := dupFence(ov.acquire); acquired != nil {
			f.fences = append(f.fences, acquired)
		}
	} else {
		f.fences = dupFences(fence, ov.acquire)
	}
	if o.traceFlips {
		f.fenceReady = signalled(f.fences)
	}
	o.setAsync(async)
	o.commitRecovered()
	o.frame.begin(f, time.Now())
	return nil
}

// frameTest is a TEST_ONLY of the frame commit as commitWithRect builds it,
// with the colour state pc and ov.color, and the connector content hint only
// when withContent. It reports whether KMS takes it. frameReq is still the
// caller's: it uses probeReq.
func (o *Output) frameTest(fb uint32, fence *os.File, vrr bool, cur cursorState, ov overlayWin, rect planeRect, pc colorUse, withContent bool) bool {
	req := &o.probeReq
	req.reset()
	o.primaryRectProps(req, fb, rect)
	o.primaryColorProps(req, pc.mode)
	req.set(o.crtc, o.vrrProp, boolValue(vrr))
	if o.cursor != nil {
		o.cursor.props(req, o.crtc, cur)
	}
	if ov.buf != 0 || o.overlayOn != 0 {
		o.overlayProps(req, ov)
	} else {
		o.overlayColorProps(req, ov.color.mode)
	}
	if withContent {
		o.contentProps(req)
	}
	o.fenceProp(req, o.primary, fence)
	return o.k.commit(req, atomicTestOnly, 0) == nil
}

// commitState commits a cursor or VRR change without a new frame.
func (o *Output) commitState(vrr bool) error {
	o.observeSecurity()
	if o.protected {
		return errSecurityScene
	}
	if !o.stateChanged(vrr) {
		// A change undone before its commit holds nothing.
		o.stateAt, o.cursorHeld = time.Time{}, false
		return nil
	}
	if !o.stateDue(time.Now(), monotonic()) {
		return nil // a frame before then carries it; else the state timer
	}
	req := &o.stateReq
	req.reset()
	cur := cursorState{}
	// A move back to the applied state holds nothing.
	o.cursorHeld = false
	if o.cursor != nil {
		cur = o.cursor.desired()
		if cur != o.cursor.applied {
			if o.cursorWaits(time.Now()) {
				o.cursorHeld = true
				cur = o.cursor.applied
			} else {
				o.cursor.props(req, o.crtc, cur)
			}
		}
	}
	if vrr != o.vrrOn {
		req.set(o.crtc, o.vrrProp, boolValue(vrr))
	}
	o.contentProps(req)
	if len(req.objs) == 0 {
		return nil
	}
	o.observeSecurity()
	if o.protected {
		return errSecurityScene
	}
	if err := o.k.commit(req, atomicNonblock|flipEventFlag, o.frame.userData(userState)); err != nil {
		if o.colorConflict(err, o.cursor != nil && cur.on && cur != o.cursor.applied) {
			// A plane shows the pipeline and KMS refuses the cursor with
			// it: the next frame is composed.
			return errOverlayDropped
		}
		if o.overlayConflict(err, o.overlayOn) {
			// The next frame is composed without the overlay.
			return errOverlayDropped
		}
		if cur.on && errors.Is(err, unix.EINVAL) && o.cursorRefused() {
			return o.commitState(vrr)
		}
		if o.contentProp != 0 && o.contentWanted != o.contentValue && errors.Is(err, unix.EINVAL) {
			without := &o.withoutReq
			without.reset()
			if o.cursor != nil && cur != o.cursor.applied {
				o.cursor.props(without, o.crtc, cur)
			}
			if vrr != o.vrrOn {
				without.set(o.crtc, o.vrrProp, boolValue(vrr))
			}
			if len(without.objs) == 0 || o.k.commit(without, atomicTestOnly, 0) == nil {
				o.contentProp = 0
				o.log.Warn().Err(err).Msg("content type refused; disabled")
				return o.commitState(vrr)
			}
		}
		return err
	}
	if o.cursor != nil {
		o.cursor.committed(cur)
	}
	if vrr != o.vrrOn {
		o.log.Info().Bool("vrr", vrr).Str("connector", o.conn.name).Msg("vrr")
	}
	o.setVRR(vrr)
	o.contentValue = o.contentWanted
	o.flipStats.stateCommits++
	o.commitRecovered()
	o.frame.begin(pendingFrame{}, time.Now())
	return nil
}

// commitScanout flips a client buffer. It reports false when KMS refused
// the buffer: the frame must be composed.
func (o *Output) commitScanout(fb uint32, c domain.SurfaceContent, f pendingFrame) (bool, error) {
	return o.commitScanoutRect(fb, c, f, fullPlaneRect(o.Width(), o.Height()), colorBypass)
}

// commitScanoutRect flips a client buffer at rect, shown with colour mode.
func (o *Output) commitScanoutRect(fb uint32, c domain.SurfaceContent, f pendingFrame, rect planeRect, mode colorMode) (bool, error) {
	cfb := o.clientFBs[c.DMABuf.ID]
	// Drivers refuse async flips that change the format or modifier: the
	// flip from the composed image into scanout waits for vblank.
	async := c.Async && o.tearing && o.shown != 0 && !cfb.noAsync
	vrr := o.wantVRR(true)
	f.queued, f.zeroCopy = c.DMABuf.ID, c.ID
	// Explicit sync: KMS waits on the client's acquire fence. Wayland may
	// close its file at any time: commit a duplicate taken while it is
	// held open (the kernel keeps its own reference).
	fence := dupFence(c.Acquire)
	if fence != nil {
		defer o.closeFence(fence)
	}
	pc := colorUse{mode: mode, format: c.DMABuf.Format}
	err := o.commitWithRect(fb, fence, async, vrr, f, overlayWin{}, rect, pc)
	if err != nil && async && errors.Is(err, unix.EINVAL) {
		// Refused (e.g. not a fast update): this buffer flips at vblank
		// from now on.
		o.log.Debug().Err(err).Str("connector", o.conn.name).Msg("async flip refused")
		cfb.noAsync = true
		err = o.commitRect(fb, fence, false, vrr, f, overlayWin{}, rect, pc)
	}
	if errors.Is(err, unix.ENOMEM) && !retryableProtected(err) {
		o.scanoutPausedUntil = time.Now().Add(nomemScanoutPause)
		o.setScanoutReason("nomem")
		o.renderLog.Info().Err(err).Str("connector", o.conn.name).Msg("scanout pin failed; composing")
		return false, nil
	}
	if errors.Is(err, errColorRefused) {
		// KMS takes the buffer without the pipeline: compose it; the
		// refusal is cached, the buffer is not marked failed.
		o.setScanoutReason("color_refused")
		return false, nil
	}
	if err != nil && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ERANGE)) {
		// KMS refuses this buffer on the plane: compose it instead.
		o.renderLog.Info().Err(err).Uint32("format", c.DMABuf.Format).Uint64("modifier", c.DMABuf.Modifier).Msg("scanout flip refused")
		cfb.failed = "flip_refused"
		o.setScanoutReason("flip_refused")
		return false, nil
	}
	if err == nil {
		o.queued = c.DMABuf.ID
	}
	return true, err
}

// commitFailed handles refusals that keep the output: busy or memory
// pressure (retried), protected preparation, or DRM master lost mid-switch
// (the seat disable follows).
func (o *Output) commitFailed(err error, enabled *bool) bool {
	switch {
	case errors.Is(err, errSecurityScene), errors.Is(err, errProtectionPending):
		return true // retry at the owner boundary, never certify stale work
	case errors.Is(err, unix.EBUSY):
		// Any CRTC event can unblock a refusal; absent one, retry on time.
		if o.frame.busy(time.Now()) {
			o.log.Info().Err(err).Str("connector", o.conn.name).Msg("commit busy")
		}
		if o.protected && !o.securityPrepared {
			o.deferProtection() // bounded: a busy protected attempt never spins
		}
		return true
	case retryableProtected(err):
		// Protection stays latched and the output stays registered, dark.
		// Never stop the output: that would remove it from Wayland while the
		// session stays locked. Retry later; no proof is sent meanwhile.
		o.deferProtection()
		o.log.Warn().Err(err).Str("connector", o.conn.name).Dur("retry_in", o.protectBackoff).Msg("protected commit refused; output stays protected, retrying")
		return true
	case errors.Is(err, unix.ENOMEM):
		now := time.Now()
		previous := o.frame.lastNomem
		attempt, newRun := o.frame.nomem(now)
		age := now.Sub(o.frame.nomemSince)
		switch {
		case newRun:
			o.log.Warn().Err(err).Str("connector", o.conn.name).Dur("retry_in", o.frame.nomemBackoff).Msg("commit refused for memory; keeping last frame, retrying")
		case previous.Sub(o.frame.nomemSince) < nomemWarnAfter && age >= nomemWarnAfter:
			o.log.Warn().Str("connector", o.conn.name).Int("attempts", attempt).Dur("age", age).Msg("commit still refused for memory; keeping last frame, retrying")
		default:
			o.log.Debug().Str("connector", o.conn.name).Int("attempts", attempt).Dur("age", age).Dur("retry_in", o.frame.nomemBackoff).Msg("commit refused for memory")
		}
		return true
	case lostMaster(err):
		// Nothing retries this refusal: the output waits for the next seat
		// change, so an operator needs to see it.
		o.loseMaster(enabled)
		o.log.Warn().Err(err).Str("connector", o.conn.name).Msg("commit refused without DRM master")
		return true
	}
	o.log.Error().Err(err).Msg("commit")
	return false
}

// enableFailed handles a refused enable. A lost master is expected right
// after a VT switch and the caller retries it (refuseMaster warns when the
// retries run out), so it logs at info; other refusals go to commitFailed.
func (o *Output) enableFailed(err error, enabled *bool) bool {
	if !lostMaster(err) {
		return o.commitFailed(err, enabled)
	}
	o.loseMaster(enabled)
	o.log.Info().Err(err).Str("connector", o.conn.name).Msg("enable refused without DRM master")
	return true
}

// loseMaster disables the output after a refusal for lack of DRM master.
func (o *Output) loseMaster(enabled *bool) {
	o.observeSecurity()
	if o.protected {
		o.invalidateSecurity()
	}
	*enabled = false
}

// commitRecovered reports only an accepted commit, never a refused frame.
func (o *Output) commitRecovered() {
	if attempts, outage := o.frame.nomemRecovered(time.Now()); attempts > 0 {
		o.log.Info().Str("connector", o.conn.name).Int("attempts", attempts).Dur("outage", outage).Msg("commit recovered")
	}
}
