package vulkan

import (
	"time"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"

	vk "bnema.dev/purego-vulkan/vulkan"
)

// idleTTL is how long a client buffer cache survives undrawn in wall-clock
// time. An idle output renders no frame, so importTTL alone never frees
// the GPU copies and imports of windows that left the screen.
const idleTTL = 20 * time.Second

// hiddenTTL is idleTTL for the wl_shm copies of windows the
// last scene lists as Hidden (another workspace, a hidden stash): they are
// suspended, so their content will not change before they are shown again,
// and a window coming back is copied again in the frame that draws it. Trim
// dates frames at its own calls, so the real delay runs from the first call
// after the window left the screen.
const hiddenTTL = 5 * time.Second

// trimMark is the last frame recorded when Trim ran at a time.
type trimMark struct {
	frame uint64
	at    time.Time
}

// Trim frees the GPU copies and dmabuf imports not drawn
// for idleTTL, and the objects of frames the GPU finished, without a new
// frame. What the last frame drew stays: it is on screen and a redraw
// would copy it again. The output calls it periodically on its goroutine.
func (r *Renderer) Trim(now time.Time) error {
	if r.lost {
		return ports.ErrDeviceLost
	}
	// An idle output keeps its oldest mark: the frame is the same.
	if n := len(r.marks); n == 0 || r.marks[n-1].frame != r.frame {
		r.marks = append(r.marks, trimMark{frame: r.frame, at: now})
	}
	// A cutoff is the newest mark at least a TTL old: everything last drawn
	// at or before it has been undrawn for that TTL. h is the mark for
	// hiddenTTL, i the (older or equal) one for idleTTL.
	i, h := -1, -1
	for j, m := range r.marks {
		age := now.Sub(m.at)
		if age >= idleTTL {
			i = j
		}
		if age >= hiddenTTL {
			h = j
		}
	}
	if h >= 0 {
		hiddenCutoff := r.marks[h].frame
		var cutoff uint64 // frames start at 1: 0 frees nothing
		if i >= 0 {
			cutoff = r.marks[i].frame
			r.marks = append(r.marks[:0], r.marks[i:]...)
		}
		stale := func(last uint64, win domain.WindowID) bool {
			if last >= r.frame {
				return false
			}
			if _, hidden := r.hidden[win]; hidden {
				return last <= hiddenCutoff
			}
			return last <= cutoff
		}
		for key, s := range r.shm {
			if stale(s.last, key.win) {
				r.retireShm(s)
				r.removeShm(key)
				continue
			}
			// A visible window that once animated can hold a second GPU copy
			// that is no longer needed once it settles; retire the stale slot
			// and keep bufs[0] populated.
			if s.bufs[0] != nil && s.bufs[1] != nil {
				for j, c := range s.bufs {
					if stale(c.gpu.last, key.win) {
						r.retire(c.gpu.last, func() { r.freeShmCopy(c) })
						s.bufs[j] = nil
						if s.bufs[0] == nil {
							s.bufs[0], s.bufs[1] = s.bufs[1], nil
						}
						break
					}
				}
			}
		}
		for id, im := range r.imports {
			if stale(im.last, 0) {
				r.retire(im.last, func() { r.release(im) })
				delete(r.imports, id)
			}
		}
	}
	if err := r.trimCaptures(now); err != nil {
		return err
	}
	if err := r.poll(); err != nil {
		return err
	}
	if i >= 0 {
		r.trimCompose(r.marks[0].frame)
	}
	return nil
}

// poll records the frames the GPU finished, without waiting, and frees
// what they held.
func (r *Renderer) poll() error {
	if r.lost {
		return ports.ErrDeviceLost
	}
	var pending uint64 // oldest frame still running, 0: none
	for i := range r.slots {
		s := &r.slots[i]
		if !s.busy {
			continue
		}
		res := r.gpu.dd.WaitForFences(r.gpu.device, 1, &s.fence, 1, 0)
		if res == vk.Timeout || res == vk.NotReady {
			if pending == 0 || s.frame < pending {
				pending = s.frame
			}
			continue
		}
		if err := r.noteLoss(checked("vkWaitForFences", res)); err != nil {
			return err
		}
		if err := r.noteLoss(checked("vkResetFences", r.gpu.dd.ResetFences(r.gpu.device, 1, &s.fence))); err != nil {
			return err
		}
		s.busy = false
	}
	if pending == 0 {
		// Nothing runs: frames recorded but never submitted have no GPU
		// work either (like idle).
		r.completed = r.frame
		if r.inRender {
			// The current walk can already reference resources, but its
			// commands have not been submitted yet.
			r.completed = r.frame - 1
		}
	} else {
		r.completed = max(r.completed, pending-1)
	}
	r.runDeferred()
	return nil
}

// noteHidden records the windows s lists as Hidden: they are not drawn, so
// Trim frees their copies after hiddenTTL instead of idleTTL.
func (r *Renderer) noteHidden(s domain.Scene) {
	clear(r.hidden)
	for _, w := range s.Windows {
		if w.Hidden && !w.Popup {
			r.hidden[w.ID] = struct{}{}
		}
	}
}

// trimCaptures reclaims capture-only storage without waiting on the device.
// Output owners call Trim periodically; there is no per-capture timer. A live
// lease (including one held by the pipeline worker) pins the entire capture
// pass. Returned leases can still have GPU copies running, so poll all fences
// before destroying shared SDR/PQ passes and slot-owned cursor resources.
func (r *Renderer) trimCaptures(now time.Time) error {
	// Activity between ticks is dated conservatively at this tick, just as
	// frame cache use is dated by Trim's marks. Returning a lease also counts
	// as use, so a long-lived lease gets a full idle period after its return.
	if r.captureUsed {
		r.captureIdleSince = now
		r.captureUsed = false
	}
	if now.Sub(r.captureIdleSince) < idleTTL {
		return nil
	}
	for _, s := range r.captures {
		if s.leased {
			return nil
		}
	}
	pending := false
	for _, s := range r.captures {
		if err := r.reapCopies(s); err != nil {
			return err
		}
		if len(s.copies) > 0 {
			pending = true
		}
		if s.pending {
			switch res := r.captureSync().fenceStatus(s.fence); res {
			case vk.Success:
			case vk.Timeout, vk.NotReady:
				pending = true
			default:
				return r.noteLoss(checked("vkWaitForFences(capture trim)", res))
			}
		}
	}
	if pending {
		return nil
	}
	r.destroyCaptures()
	r.destroyCapturePQ()
	return nil
}
