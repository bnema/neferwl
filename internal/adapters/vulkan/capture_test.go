package vulkan

import (
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/bnema/neferwl/internal/adapters/syncfile"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"

	vk "bnema.dev/purego-vulkan/vulkan"
	"github.com/stretchr/testify/mock"
	"golang.org/x/sys/unix"
)

// requireCaptureSync skips only integration tests that need kernel sync-file
// export. Software Vulkan devices can still exercise Pixels and rendering.
func requireCaptureSync(t *testing.T, r *Renderer) {
	t.Helper()
	if !r.syncFD || !r.gpu.dd.HasGetSemaphoreFdKHR() {
		t.Skip("Vulkan sync-file export unavailable")
	}
}

// captureWait leases a capture of the last frame and waits for it.
func captureWait(t *testing.T, r *Renderer) ports.CaptureFrame {
	t.Helper()
	requireCaptureSync(t, r)
	cf, err := r.BeginCapture()
	if err != nil {
		t.Fatal(err)
	}
	if done := cf.Done(); done != nil {
		if err := syncfile.Wait(context.Background(), done); err != nil {
			t.Fatal(err)
		}
	}
	return cf
}

func TestCaptureLastFrameRegion(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	if _, err := r.BeginCapture(); err == nil {
		t.Fatal("capture before any frame accepted")
	}
	if err := render(r, domain.Scene{Background: "#123456"}, nil); err != nil {
		t.Fatal(err)
	}
	if r.captures != nil {
		t.Fatal("slots allocated before the first capture")
	}
	cf := captureWait(t, r)
	if len(r.captures) != captureSlots {
		t.Fatalf("%d slots", len(r.captures))
	}
	dst := make([]byte, 24)
	if err := cf.Read(image.Rect(2, 3, 4, 5), dst, 12); err != nil {
		t.Fatal(err)
	}
	for _, at := range []int{0, 4, 12, 16} {
		if got := dst[at : at+4]; got[0] != 0x56 || got[1] != 0x34 || got[2] != 0x12 || got[3] != 255 {
			t.Fatalf("pixel %d: %x", at, got)
		}
	}
	if err := cf.Read(image.Rect(-1, 0, 1, 1), dst, 12); err == nil {
		t.Fatal("invalid region accepted")
	}
	if err := cf.Read(image.Rect(0, 0, 2, 2), dst[:10], 8); err == nil {
		t.Fatal("short destination accepted")
	}
	// A stride near MaxInt must not overflow the row arithmetic.
	if err := cf.Read(image.Rect(0, 0, 2, 2), dst, math.MaxInt-1); err == nil {
		t.Fatal("overflowing stride accepted")
	}
	if err := cf.Read(image.Rect(0, 0, 2, 2), dst, math.MaxInt); err == nil {
		t.Fatal("MaxInt stride accepted")
	}
	// A one-row read needs only w*4 bytes whatever the stride.
	if err := cf.Read(image.Rect(0, 0, 2, 1), dst[:8], math.MaxInt); err != nil {
		t.Fatal(err)
	}
	r.EndCapture(cf)
	if err := cf.Read(image.Rect(2, 3, 4, 5), dst, 12); err == nil {
		t.Fatal("read after EndCapture accepted")
	}
	r.EndCapture(cf) // idempotent
}

// Every slot leased: the next capture fails at once; returning one
// frees it again once its copy finished.
func TestCaptureSlotsBounded(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	if err := render(r, domain.Scene{Background: "#ff0000"}, nil); err != nil {
		t.Fatal(err)
	}
	leaseAll := func() (leased []ports.CaptureFrame) {
		for range captureSlots {
			leased = append(leased, captureWait(t, r))
		}
		return leased
	}
	leased := leaseAll()
	if _, err := r.BeginCapture(); !errors.Is(err, ports.ErrCaptureBusy) {
		t.Fatalf("capture past the last slot: %v", err)
	}
	r.EndCapture(leased[0])
	// The first copy finished (waited above): its fence polls signalled.
	c := captureWait(t, r)
	dst := make([]byte, 4)
	if err := c.Read(image.Rect(0, 0, 1, 1), dst, 4); err != nil {
		t.Fatal(err)
	}
	if dst[2] != 255 || dst[1] != 0 || dst[0] != 0 {
		t.Fatalf("pixel %v", dst)
	}
	for _, f := range leased[1:] {
		r.EndCapture(f)
	}
	r.EndCapture(c)
	// Pixels never takes a leased slot: with all out it reports nil.
	leased = leaseAll()
	if img := r.Pixels(); img != nil {
		t.Fatal("Pixels stole a leased slot")
	}
	for _, f := range leased {
		r.EndCapture(f)
	}
	if img := r.Pixels(); img == nil || img.RGBAAt(0, 0) != (color.RGBA{255, 0, 0, 255}) {
		t.Fatalf("Pixels after release: %v", img)
	}
	// Frames of a closed renderer are invalid, and Close survives leases
	// still out.
	d := captureWait(t, r)
	r.Close()
	if err := d.Read(image.Rect(0, 0, 1, 1), dst, 4); err == nil {
		t.Fatal("read after Close accepted")
	}
	r.EndCapture(d)
}

// A returned slot whose copy has not finished is not reused: the poll
// sees the fence unsignalled. Simulated by marking the slot pending with
// its fence reset.
func TestCaptureReturnedSlotWaitsForFence(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	if err := render(r, domain.Scene{Background: "#00ff00"}, nil); err != nil {
		t.Fatal(err)
	}
	a := captureWait(t, r)
	b := captureWait(t, r)
	r.EndCapture(a)
	r.EndCapture(b)
	for _, s := range r.captures {
		// The copies finished (waited above); reset only signalled fences.
		if err := checked("vkWaitForFences", r.gpu.dd.WaitForFences(r.gpu.device, 1, &s.fence, 1, math.MaxUint64)); err != nil {
			t.Fatal(err)
		}
		if err := checked("vkResetFences", r.gpu.dd.ResetFences(r.gpu.device, 1, &s.fence)); err != nil {
			t.Fatal(err)
		}
		s.pending = true
	}
	if _, err := r.BeginCapture(); !errors.Is(err, ports.ErrCaptureBusy) {
		t.Fatalf("pending slots reused: %v", err)
	}
	// Signal them again with an empty submit, then the poll frees them.
	for _, s := range r.captures {
		if err := checked("vkQueueSubmit", r.gpu.dd.QueueSubmit(r.q.q, 0, nil, s.fence)); err != nil {
			t.Fatal(err)
		}
		if err := checked("vkWaitForFences", r.gpu.dd.WaitForFences(r.gpu.device, 1, &s.fence, 1, math.MaxUint64)); err != nil {
			t.Fatal(err)
		}
	}
	c := captureWait(t, r)
	r.EndCapture(c)
	if _, err := r.captureSize(); err != nil {
		t.Fatal(err)
	}
	if r.captures[0].fence == 0 || r.captures[0].done == vk.Semaphore(0) {
		t.Fatal("slot objects missing")
	}
}

// A device without sync-file export refuses protocol capture before allocating
// slots, but keeps synchronous debug screenshots functional (e.g. lavapipe).
func TestCaptureWithoutSyncFileExport(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	r.syncFD = false
	if err := render(r, domain.Scene{Background: "#123456"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.BeginCapture(); err == nil || !strings.Contains(err.Error(), "sync file export") {
		t.Fatalf("capture without sync-file export: %v", err)
	}
	if r.captures != nil {
		t.Fatal("unsupported capture allocated slots")
	}
	pixels := r.Pixels()
	if pixels == nil || pixels.RGBAAt(0, 0) != (color.RGBA{0x12, 0x34, 0x56, 255}) {
		t.Fatalf("debug screenshot without sync-file export: %v", pixels)
	}
}

// The capture size cap admits two 5K slots and rejects 8K.
func TestCaptureSizeCap(t *testing.T) {
	r := &Renderer{width: 5120, height: 2880}
	if _, err := r.captureSize(); err != nil {
		t.Fatalf("5K rejected: %v", err)
	}
	r.width, r.height = 7680, 4320
	if _, err := r.captureSize(); err == nil {
		t.Fatal("8K accepted")
	}
	r.width, r.height = 0, 4320
	if _, err := r.captureSize(); err == nil {
		t.Fatal("empty accepted")
	}
}

// captureSDR follows the documented curve: exact below the knee, a
// monotonic shoulder above it that never saturates, hue kept, and
// negative components desaturated toward luminance.
func TestCaptureCurve(t *testing.T) {
	for _, x := range []float64{0, 0.25, 0.5, 0.9} {
		if got := captureCurve(x); got != x {
			t.Fatalf("curve(%v) = %v", x, got)
		}
	}
	prev := captureCurve(0.9)
	for _, x := range []float64{1, 1.5, 2, 4.93, 10, 100} {
		got := captureCurve(x)
		if got <= prev || got >= 1 {
			t.Fatalf("curve(%v) = %v after %v", x, got, prev)
		}
		prev = got
	}
	// Diffuse white stays bright; 2x and 5x (1000 nits) white stay
	// distinct from each other and from saturation.
	white := captureSDR([3]float64{1, 1, 1})
	twice := captureSDR([3]float64{2, 2, 2})
	peak := captureSDR([3]float64{4.93, 4.93, 4.93})
	if white[0] < 240 || white[0] != white[1] || white[1] != white[2] {
		t.Fatalf("diffuse white %v", white)
	}
	if white[0] >= twice[0] || twice[0] >= peak[0] || peak[0] == 255 {
		t.Fatalf("shoulder white %v 2x %v 5x %v", white, twice, peak)
	}
	// Bright red keeps its hue: green and blue stay zero.
	if px := captureSDR([3]float64{4, 0, 0}); px[1] != 0 || px[2] != 0 || px[0] <= captureSDR([3]float64{0.9, 0, 0})[0] {
		t.Fatalf("bright red %v", px)
	}
	// A BT.2020 red outside BT.709 (negative green and blue) is mixed
	// toward its luminance until the most negative component (green)
	// is zero; blue rises a little above zero, red stays dominant.
	in := [3]float64{1.2, -0.1, -0.05}
	px := captureSDR(in)
	if px[1] != 0 || px[2] == 0 || px[2] > 60 || px[0] < 200 {
		t.Fatalf("out-of-gamut red %v", px)
	}
	// The desaturation keeps luminance: the sRGB-decoded result has the
	// input's Y (0.18) within rounding.
	dec := func(b uint8) float64 {
		v := float64(b) / 255
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	if y := 0.2126*dec(px[0]) + 0.7152*dec(px[1]) + 0.0722*dec(px[2]); math.Abs(y-0.18) > 0.01 {
		t.Fatalf("luminance %.3f after gamut reduction of %v", y, px)
	}
	if nan := captureSDR([3]float64{math.NaN(), math.Inf(1), -1}); nan[0] != 0 || nan[1] < 250 {
		t.Fatalf("NaN/Inf %v", nan)
	}
}

// The lease object of a slot is reused, and a stale handle reports invalid.
func TestCaptureLeaseReused(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	if err := render(r, domain.Scene{Background: "#0000ff"}, nil); err != nil {
		t.Fatal(err)
	}
	first := captureWait(t, r)
	r.EndCapture(first)
	second := captureWait(t, r)
	if second != first {
		t.Fatal("lease object not reused")
	}
	r.EndCapture(second)
	dst := make([]byte, 4)
	if err := second.Read(image.Rect(0, 0, 1, 1), dst, 4); err == nil {
		t.Fatal("stale lease read accepted")
	}
}

// pollSyncFile waits for a sync file without allocating (syncfile.Wait
// builds its poll set per call).
func pollSyncFile(f *os.File, fds []unix.PollFd) error {
	fds[0] = unix.PollFd{Fd: int32(f.Fd()), Events: unix.POLLIN}
	for {
		n, err := unix.Poll(fds, 1000)
		switch {
		case errors.Is(err, unix.EINTR):
		case err != nil:
			return err
		case n > 0 && fds[0].Revents&unix.POLLIN != 0:
			return nil
		case n > 0:
			return errors.New("sync file poll error")
		default:
			return errors.New("sync file poll timeout")
		}
	}
}

// openFDs counts the process's open descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	return len(ents)
}

// fdSet maps each open descriptor to its target. A leak check compares sets,
// not counts: a finalizer of an earlier test may close one of its files at
// any time and hide a leak in a count, or fail an exact count. It is a
// snapshot heuristic, not descriptor identity: a leak that reuses a closed
// number with the same target (an anonymous sync file, say) goes unseen.
type fdSet map[string]string

func openFDSet(t *testing.T) fdSet {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	set := make(fdSet, len(ents))
	for _, e := range ents {
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue // closed since ReadDir (the ReadDir fd itself among them)
		}
		set[e.Name()] = target
	}
	return set
}

// requireNoNewFDs fails when a descriptor is open now that was not in before.
func requireNoNewFDs(t *testing.T, before fdSet, what string) {
	t.Helper()
	var added []string
	for fd, target := range openFDSet(t) {
		if before[fd] != target {
			added = append(added, fd+" -> "+target)
		}
	}
	if len(added) > 0 {
		slices.Sort(added)
		t.Errorf("%s: descriptors leaked: %s", what, strings.Join(added, ", "))
	}
}

// The renderer capture cycle (lease, wait for the copy, read the rows,
// return the lease) allocates nothing once the slots exist, on the SDR and
// the HDR conversion path, and holds a constant number of descriptors: the
// slot keeps its sync file for every lease. No mock stands in the measured
// closure.
func TestCaptureCycleAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation budgets are not stable under the race runtime")
	}
	for _, tc := range []struct {
		name string
		new  func(*testing.T) *Renderer
	}{
		{"sdr", func(t *testing.T) *Renderer {
			r := newTestRenderer(t, 16, 8)
			t.Cleanup(r.Close)
			return r
		}},
		{"hdr", hdrTestRenderer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.new(t)
			requireCaptureSync(t, r)
			if err := render(r, domain.Scene{Seq: 1, Background: "#3060c0"}, nil); err != nil {
				t.Fatal(err)
			}
			dst := make([]byte, 16*8*4)
			fds := make([]unix.PollFd, 1)
			region := image.Rect(0, 0, 16, 8)
			var cycleErr error
			cycle := func() {
				cf, err := r.BeginCapture()
				if err != nil {
					cycleErr = err
					return
				}
				if done := cf.Done(); done != nil {
					if err := pollSyncFile(done, fds); err != nil {
						cycleErr = err
					}
				}
				if err := cf.Read(region, dst, 16*4); err != nil {
					cycleErr = err
				}
				r.EndCapture(cf)
			}
			cycle() // creates the slots, the capture pass and the sync files
			cycle()
			if cycleErr != nil {
				t.Fatal(cycleErr)
			}
			fdsBefore := openFDSet(t)
			// The cycle crosses into Vulkan through purego, whose argument pool
			// drops items under the race detector; the zero count is only
			// meaningful without it.
			if allocs := testing.AllocsPerRun(50, cycle); allocs != 0 && !raceEnabled {
				t.Errorf("%.1f allocations per capture cycle, want 0", allocs)
			}
			if cycleErr != nil {
				t.Fatal(cycleErr)
			}
			requireNoNewFDs(t, fdsBefore, "capture cycles")
			if dst[0] == 0 && dst[1] == 0 && dst[2] == 0 {
				t.Error("capture read back black")
			}
		})
	}
}

// adoptSync takes ownership of the descriptor it is given: the first one is
// wrapped, a later one is moved onto the same descriptor number and its
// source is closed, so nothing leaks and nothing is closed twice.
func TestCaptureAdoptSync(t *testing.T) {
	pipe := func() (r, w int) {
		var p [2]int
		if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
			t.Fatal(err)
		}
		return p[0], p[1]
	}
	r1, w1 := pipe()
	r2, w2 := pipe()
	t.Cleanup(func() { _ = unix.Close(w1); _ = unix.Close(w2) })
	var s captureSlot
	if err := s.adoptSync(r1); err != nil {
		t.Fatal(err)
	}
	if s.syncFD != r1 || s.file == nil {
		t.Fatalf("first adoption: fd %d file %v, want %d", s.syncFD, s.file, r1)
	}
	file := s.file
	if err := s.adoptSync(r2); err != nil {
		t.Fatal(err)
	}
	if s.file != file || s.syncFD != r1 {
		t.Fatalf("second adoption replaced the file: %p fd %d", s.file, s.syncFD)
	}
	if _, err := unix.FcntlInt(uintptr(r2), unix.F_GETFD, 0); err != unix.EBADF {
		t.Errorf("source descriptor still open after the move: %v", err)
	}
	if _, err := unix.Write(w2, []byte{7}); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, err := s.file.Read(b[:]); err != nil || n != 1 || b[0] != 7 {
		t.Fatalf("slot file does not read the second pipe: %d %v %v", n, b[0], err)
	}
	// A failed move still closes the source.
	r3, w3 := pipe()
	t.Cleanup(func() { _ = unix.Close(w3) })
	bad := captureSlot{file: file, syncFD: -1}
	if err := bad.adoptSync(r3); err == nil {
		t.Error("move onto an invalid descriptor accepted")
	}
	if _, err := unix.FcntlInt(uintptr(r3), unix.F_GETFD, 0); err != unix.EBADF {
		t.Errorf("source descriptor leaked by a failed move: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Errorf("slot file close: %v", err)
	}
}

// A slot keeps one descriptor for its sync files: it is the same number and
// the same file for every lease, closed once by Close, and a lease the
// device finished at export (no sync file) hands out none.
func TestCaptureSyncFileOwnership(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	requireCaptureSync(t, r)
	closed := false
	defer func() {
		if !closed {
			r.Close()
		}
	}()
	if err := render(r, domain.Scene{Background: "#00ff00"}, nil); err != nil {
		t.Fatal(err)
	}
	before := openFDs(t)
	cf := captureWait(t, r).(*captureFrame)
	s := cf.slot
	file, fd := cf.Done(), s.syncFD
	if file == nil || s.file != file {
		t.Fatalf("first lease: done %v, slot file %v", file, s.file)
	}
	r.EndCapture(cf)
	if cf.Done() != nil {
		t.Error("ended lease still exposes the sync file")
	}
	if _, err := file.Stat(); err != nil {
		t.Errorf("EndCapture closed the slot's sync file: %v", err)
	}
	for range 4 {
		next := captureWait(t, r).(*captureFrame)
		if next.slot == s {
			if next.Done() != file || s.syncFD != fd {
				t.Fatalf("slot sync file changed: %p fd %d, was %p fd %d", next.Done(), s.syncFD, file, fd)
			}
		}
		r.EndCapture(next)
	}
	// Two slots, each holding one sync file.
	if held := openFDs(t) - before; held > captureSlots {
		t.Errorf("%d descriptors held by %d slots", held, captureSlots)
	}
	r.Close()
	closed = true
	if _, err := file.Stat(); err == nil {
		t.Error("Close left the slot's sync file open")
	}
	if got := openFDs(t); got > before {
		t.Errorf("%d descriptors open after Close, %d before the captures", got, before)
	}
}

// A failed sync file export fails the capture without waiting: the slot
// stays pending, its semaphore is kept until the fence polls signalled,
// and only then replaced.
func TestCaptureExportFailureKeepsSlotPending(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	requireCaptureSync(t, r)
	if err := render(r, domain.Scene{Background: "#00ff00"}, nil); err != nil {
		t.Fatal(err)
	}
	m := newMockcaptureSync(t)
	r.sync = m
	dev := deviceSync{r}
	// Slots are created on this first capture: their semaphores too.
	m.EXPECT().newSemaphore().RunAndReturn(dev.newSemaphore).Times(captureSlots)
	m.EXPECT().exportSyncFD(mock.Anything).Return(-1, vk.ErrorOutOfHostMemory).Once()
	if _, err := r.BeginCapture(); err == nil || errors.Is(err, ports.ErrCaptureBusy) {
		t.Fatalf("export failure: %v", err)
	}
	s := r.captures[0]
	old := s.done
	if !s.pending || s.leased || !s.replaceDone || s.done == 0 {
		t.Fatalf("slot after export failure: leased=%v pending=%v replace=%v", s.leased, s.pending, s.replaceDone)
	}
	// While the copy runs the slot is skipped and its semaphore is not
	// touched (no destroy expected yet).
	m.EXPECT().fenceStatus(s.fence).Return(vk.Timeout).Once()
	m.EXPECT().exportSyncFD(mock.Anything).RunAndReturn(dev.exportSyncFD).Once()
	second := captureWait(t, r) // the other slot
	if second.(*captureFrame).slot == s {
		t.Fatal("pending slot reused")
	}
	r.EndCapture(second)
	// Once the fence polls signalled the semaphore is replaced (the old
	// one destroyed only now) and the slot works again.
	if err := checked("vkWaitForFences", r.gpu.dd.WaitForFences(r.gpu.device, 1, &s.fence, 1, math.MaxUint64)); err != nil {
		t.Fatal(err)
	}
	m.EXPECT().fenceStatus(s.fence).RunAndReturn(dev.fenceStatus).Once()
	m.EXPECT().resetFence(s.fence).RunAndReturn(dev.resetFence).Once()
	m.EXPECT().destroySemaphore(old).Run(dev.destroySemaphore).Once()
	boom := errors.New("replacement failed")
	m.EXPECT().newSemaphore().Return(vk.Semaphore(0), boom).Once()
	if _, err := r.BeginCapture(); !errors.Is(err, boom) {
		t.Fatalf("semaphore replacement error: %v", err)
	}
	if s.pending || !s.replaceDone || s.done != 0 {
		t.Fatal("failed replacement lost retry state")
	}
	// Retry after the fence was already reset. No second destruction or
	// fence poll is needed, and no null semaphore may be submitted.
	m.EXPECT().newSemaphore().RunAndReturn(dev.newSemaphore).Once()
	m.EXPECT().exportSyncFD(mock.Anything).RunAndReturn(dev.exportSyncFD).Once()
	third := captureWait(t, r)
	if third.(*captureFrame).slot != s || s.replaceDone {
		t.Fatal("recovered slot not reused")
	}
	r.EndCapture(third)
	// Close destroys both semaphores.
	m.EXPECT().destroySemaphore(mock.Anything).Run(dev.destroySemaphore).Times(captureSlots)
}

// A device error from the fence poll or reset propagates instead of
// being taken as busy.
func TestCapturePollErrorPropagates(t *testing.T) {
	r := newTestRenderer(t, 8, 8)
	defer r.Close()
	if err := render(r, domain.Scene{Background: "#00ff00"}, nil); err != nil {
		t.Fatal(err)
	}
	a := captureWait(t, r)
	r.EndCapture(a)
	m := newMockcaptureSync(t)
	r.sync = m
	m.EXPECT().fenceStatus(mock.Anything).Return(vk.ErrorOutOfDeviceMemory).Once()
	if _, err := r.BeginCapture(); err == nil || errors.Is(err, ports.ErrCaptureBusy) {
		t.Fatalf("poll error: %v", err)
	}
	m.EXPECT().fenceStatus(mock.Anything).Return(vk.Success).Once()
	m.EXPECT().resetFence(mock.Anything).Return(vk.ErrorOutOfDeviceMemory).Once()
	if _, err := r.BeginCapture(); err == nil || errors.Is(err, ports.ErrCaptureBusy) {
		t.Fatalf("reset error: %v", err)
	}
	// Close destroys the semaphores through the seam.
	m.EXPECT().destroySemaphore(mock.Anything).Run(deviceSync{r}.destroySemaphore).Times(captureSlots)
}

// An fp16 client with NaN, +Inf and negative texels: the capture pass
// maps NaN to black, bounds infinity to the shoulder's ceiling and lifts
// the negative one to black, on the GPU as in captureSDR.
func TestCaptureHDRNaNInf(t *testing.T) {
	r := hdrTestRenderer(t)
	format := domain.DMABufFormat{Format: fourcc('A', 'B', '4', 'H'), Modifier: 0}
	if !slices.Contains(r.DMABuf().Formats, format) {
		t.Skip("ABGR16161616F linear import unavailable")
	}
	// x<20: NaN; 20..40: +Inf; 40..: -2.0. Alpha 1.
	texel := func(x int) uint16 {
		switch {
		case x < 20:
			return 0x7e00
		case x < 40:
			return 0x7c00
		}
		return 0xc000
	}
	f := udmabuf16(t, 64, 16, texel)
	buf := &domain.DMABuf{ID: 165, Width: 64, Height: 16, Format: format.Format, Planes: []domain.DMABufPlane{{File: f, Stride: 512}}}
	c := domain.SurfaceContent{ID: 1, Width: 64, Height: 16, Opaque: true, DMABuf: buf, Color: domain.SurfaceColor{TF: domain.ColorTFExtendedLinear, Primaries: domain.ColorPrimariesSRGB}}
	scene := domain.Scene{Windows: []domain.SceneWindow{{ID: 1, Rect: domain.Rect{W: 64, H: 16}}}}
	if err := render(r, scene, map[domain.WindowID]domain.SurfaceContent{1: c}); err != nil {
		t.Fatal(err)
	}
	img := readPixels(t, r)
	for _, tc := range []struct {
		x    int
		want [3]uint8
	}{
		{5, captureSDR([3]float64{math.NaN(), math.NaN(), math.NaN()})},
		{25, captureSDR([3]float64{math.Inf(1), math.Inf(1), math.Inf(1)})},
		{45, captureSDR([3]float64{-2, -2, -2})},
	} {
		got := img.RGBAAt(tc.x, 8)
		if !near(got, color.RGBA{tc.want[0], tc.want[1], tc.want[2], 255}, 2) {
			t.Errorf("x=%d got %v want %v", tc.x, got, tc.want)
		}
	}
	if img.RGBAAt(5, 8) != (color.RGBA{0, 0, 0, 255}) || img.RGBAAt(45, 8) != (color.RGBA{0, 0, 0, 255}) {
		t.Errorf("NaN %v / negative %v not black", img.RGBAAt(5, 8), img.RGBAAt(45, 8))
	}
	if inf := img.RGBAAt(25, 8); inf.R != 255 {
		// The shoulder's ceiling rounds to 255 at infinity.
		t.Errorf("+Inf %v", inf)
	}
}

// udmabuf16 is a linear RGBA16F client buffer whose RGB texels are v(x).
func udmabuf16(t *testing.T, w, h int, v func(x int) uint16) *os.File {
	t.Helper()
	pixels := make([]byte, w*h*8)
	for y := range h {
		for x := range w {
			i := (y*w + x) * 8
			for ch := range 3 {
				binary.LittleEndian.PutUint16(pixels[i+ch*2:], v(x))
			}
			binary.LittleEndian.PutUint16(pixels[i+6:], 0x3c00)
		}
	}
	mem, err := unix.MemfdCreate("fp16-client", unix.MFD_ALLOW_SEALING)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(mem) }()
	if err := unix.Ftruncate(mem, int64(len(pixels))); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Pwrite(mem, pixels, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(uintptr(mem), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK); err != nil {
		t.Fatal(err)
	}
	dev, err := os.OpenFile("/dev/udmabuf", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("udmabuf unavailable: %v", err)
	}
	defer func() { _ = dev.Close() }()
	arg := struct {
		memfd, flags uint32
		offset, size uint64
	}{memfd: uint32(mem), flags: 1, size: uint64(len(pixels))}
	fd, _, errno := unix.Syscall(unix.SYS_IOCTL, dev.Fd(), 0x40187542, uintptr(unsafe.Pointer(&arg)))
	if errno != 0 {
		t.Skipf("udmabuf create: %v", errno)
	}
	f := os.NewFile(fd, "fp16-client")
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// Toggling HDR while a capture is leased: the lease's mapping stays
// readable, the next captures follow the new mode, and a solid colour
// round-trips SDR → HDR → SDR within the capture curve's tolerance.
func TestCaptureSurvivesHDRToggle(t *testing.T) {
	r := hdrTestRenderer(t) // HDR, exported target
	scene := domain.Scene{Seq: 1, Background: "#c08040"}
	if err := render(r, scene, nil); err != nil {
		t.Fatal(err)
	}
	hdrShot := readPixels(t, r).RGBAAt(3, 3)
	leased := captureWait(t, r) // HDR capture held across the toggle
	r.SetHDR(0)
	if _, err := r.ExportTargets(0, nil, false); err != nil {
		t.Fatal(err)
	}
	scene.Seq++
	if err := render(r, scene, nil); err != nil {
		t.Fatal(err)
	}
	sdrShot := readPixels(t, r).RGBAAt(3, 3)
	dst := make([]byte, 4)
	if err := leased.Read(image.Rect(3, 3, 4, 4), dst, 4); err != nil {
		t.Fatal(err)
	}
	if got := (color.RGBA{dst[2], dst[1], dst[0], 255}); got != hdrShot {
		t.Fatalf("leased HDR capture changed by the toggle: %v vs %v", got, hdrShot)
	}
	r.EndCapture(leased)
	// The SDR frame is exact; the HDR capture of the same colour is
	// within the curve's rounding (coverage of the transition, not a
	// claim about the curve's look).
	if sdrShot != (color.RGBA{0xc0, 0x80, 0x40, 255}) {
		t.Fatalf("SDR %v", sdrShot)
	}
	if !near(hdrShot, sdrShot, 10) {
		t.Fatalf("HDR capture %v vs SDR %v", hdrShot, sdrShot)
	}
	// Back to HDR: the capture pass and slots are reused.
	r.SetHDR(203)
	if _, err := r.ExportTargets(1, r.gpu.hdrMods, false); err != nil {
		t.Skipf("no HDR target: %v", err)
	}
	scene.Seq++
	if err := render(r, scene, nil); err != nil {
		t.Fatal(err)
	}
	if again := readPixels(t, r).RGBAAt(3, 3); again != hdrShot {
		t.Fatalf("HDR capture after the round trip %v, before %v", again, hdrShot)
	}
}
