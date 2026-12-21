package vulkan

import (
	"image/color"
	"slices"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/domain"

	vk "bnema.dev/purego-vulkan/vulkan"
	"golang.org/x/sys/unix"
)

// trimSettled waits for the submitted GPU fences, then lets Trim collect them.
func trimSettled(t *testing.T, r *Renderer, now time.Time) {
	t.Helper()
	for i := range r.slots {
		s := &r.slots[i]
		if s.busy {
			if result := r.gpu.dd.WaitForFences(r.gpu.device, 1, &s.fence, vk.Bool32(1), uint64(5*time.Second)); result != vk.Success {
				t.Fatalf("slot %d: GPU fence did not settle: %v", i, result)
			}
		}
	}
	if err := r.Trim(now); err != nil {
		t.Fatal(err)
	}
	if len(r.deferred) != 0 {
		t.Fatalf("%d frees never ran after all slot fences settled", len(r.deferred))
	}
}

// An idle output frees the GPU copies of a window it no
// longer draws once idleTTL passed, without rendering; the window drawn
// by the last frame stays, and a window coming back is copied again.
func TestTrimFreesUndrawnSHMWithoutRender(t *testing.T) {
	r := newTestRenderer(t, 32, 32)
	defer r.Close()
	a := solidContent(t, 16, 16, color.RGBA{255, 0, 0, 255})
	a.ID, a.Seq, a.Version = 1, 1, 1
	b := solidContent(t, 16, 16, color.RGBA{0, 0, 255, 255})
	b.ID, b.Seq, b.Version = 2, 1, 1
	contents := map[domain.WindowID]domain.SurfaceContent{1: a, 2: b}
	both := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 1, Rect: domain.Rect{W: 16, H: 16}}, {ID: 2, Rect: domain.Rect{X: 16, W: 16, H: 16}}}}
	onlyB := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 2, Rect: domain.Rect{X: 16, W: 16, H: 16}}}}
	if err := render(r, both, contents); err != nil {
		t.Fatal(err)
	}
	if err := render(r, onlyB, contents); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1000, 0)
	for _, dt := range []time.Duration{0, 10 * time.Second, idleTTL - time.Second} {
		if err := r.Trim(start.Add(dt)); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.shm) != 2 {
		t.Fatalf("freed before idleTTL: copies %d", len(r.shm))
	}
	trimSettled(t, r, start.Add(idleTTL))
	if _, ok := r.shm[shmKey{win: 1}]; ok || len(r.shm) != 1 {
		t.Fatalf("undrawn copies kept: %d surfaces", len(r.shm))
	}
	// Still idle: the window on screen stays.
	if err := r.Trim(start.Add(10 * idleTTL)); err != nil {
		t.Fatal(err)
	}
	if len(r.shm) != 1 {
		t.Fatalf("shown window freed: copies %d", len(r.shm))
	}
	copied := r.copied
	if err := render(r, both, contents); err != nil {
		t.Fatal(err)
	}
	if r.copied != copied+16*16*4 {
		t.Fatalf("returning window copied %d bytes", r.copied-copied)
	}
	if got := readPixels(t, r).RGBAAt(4, 4); got != (color.RGBA{255, 0, 0, 255}) {
		t.Fatalf("returning window shows %v", got)
	}
}

// A window drawn again within idleTTL keeps its caches: frames date them.
func TestTrimKeepsRecentlyDrawn(t *testing.T) {
	r := newTestRenderer(t, 32, 32)
	defer r.Close()
	a := solidContent(t, 16, 16, color.RGBA{255, 0, 0, 255})
	a.ID, a.Seq, a.Version = 1, 1, 1
	contents := map[domain.WindowID]domain.SurfaceContent{1: a}
	shown := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 1, Rect: domain.Rect{W: 16, H: 16}}}}
	empty := domain.Scene{Background: "#000000"}
	start := time.Unix(1000, 0)
	if err := render(r, shown, contents); err != nil {
		t.Fatal(err)
	}
	if err := render(r, empty, contents); err != nil {
		t.Fatal(err)
	}
	if err := r.Trim(start); err != nil {
		t.Fatal(err)
	}
	// Back on screen, then away again just before idleTTL.
	if err := render(r, shown, contents); err != nil {
		t.Fatal(err)
	}
	if err := render(r, empty, contents); err != nil {
		t.Fatal(err)
	}
	if err := r.Trim(start.Add(idleTTL - time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.Trim(start.Add(idleTTL)); err != nil {
		t.Fatal(err)
	}
	if len(r.shm) != 1 {
		t.Fatalf("drawn %v ago but freed", time.Second)
	}
	if err := r.Trim(start.Add(2*idleTTL - time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(r.shm) != 0 {
		t.Fatalf("kept after idleTTL: copies %d", len(r.shm))
	}
}

// A dmabuf import left undrawn is released by Trim without a frame.
func TestTrimReleasesUndrawnDMABuf(t *testing.T) {
	r := newTestRenderer(t, 80, 32)
	defer r.Close()
	linear := domain.DMABufFormat{Format: fourcc('A', 'R', '2', '4'), Modifier: 0}
	if !slices.Contains(r.DMABuf().Formats, linear) {
		t.Skipf("linear ARGB8888 not importable: %+v", r.DMABuf())
	}
	f := udmabuf(t, 64, 16, func(int, int) [4]byte { return [4]byte{0, 0, 255, 255} })
	buf := &domain.DMABuf{ID: 9, Width: 64, Height: 16, Format: linear.Format, Planes: []domain.DMABufPlane{{File: f, Stride: 256}}}
	scene := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 1, Rect: domain.Rect{W: 64, H: 16}}}}
	contents := map[domain.WindowID]domain.SurfaceContent{1: {ID: 1, Width: 64, Height: 16, DMABuf: buf}}
	if err := render(r, scene, contents); err != nil {
		t.Fatal(err)
	}
	if err := render(r, domain.Scene{Background: "#000000"}, nil); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1000, 0)
	if err := r.Trim(start); err != nil {
		t.Fatal(err)
	}
	trimSettled(t, r, start.Add(idleTTL))
	if len(r.imports) != 0 {
		t.Fatalf("imports %d", len(r.imports))
	}
}

// poll frees what a finished frame held without waiting for it.
func TestTrimPollsFinishedFrames(t *testing.T) {
	r := newTestRenderer(t, 32, 32)
	defer r.Close()
	if !r.syncFD {
		t.Skip("frames are finished on return without sync files")
	}
	done, err := r.Render(domain.Scene{Background: "#000000"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done == nil {
		t.Skip("frame finished on return")
	}
	defer func() { _ = done.Close() }()
	freed := false
	r.retire(r.frame, func() { freed = true })
	// The frame's sync file becomes readable when the GPU finished it: wait
	// for that once, then one Trim polls the fences.
	fds := []unix.PollFd{{Fd: int32(done.Fd()), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, 5000)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Fatal("frame never finished")
		}
		break
	}
	if err := r.Trim(time.Now()); err != nil {
		t.Fatal(err)
	}
	if !freed {
		t.Fatal("finished frame not polled")
	}
	if r.completed != r.frame {
		t.Fatalf("completed %d, frame %d", r.completed, r.frame)
	}
}

// A window the last scene lists as Hidden (another workspace) loses its
// GPU copy after hiddenTTL, while a window that merely left the
// scene keeps them until idleTTL; the hidden window is copied again, with the
// right pixels, once a scene draws it.
func TestTrimFreesHiddenWindowsSooner(t *testing.T) {
	r := newTestRenderer(t, 48, 32)
	defer r.Close()
	contents := map[domain.WindowID]domain.SurfaceContent{}
	for id, c := range map[domain.WindowID]color.RGBA{1: {255, 0, 0, 255}, 2: {0, 255, 0, 255}, 3: {0, 0, 255, 255}} {
		sc := solidContent(t, 16, 16, c)
		sc.ID, sc.Seq, sc.Version = id, 1, 1
		contents[id] = sc
	}
	rect := func(i int) domain.Rect { return domain.Rect{X: 16 * i, W: 16, H: 16} }
	all := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 1, Rect: rect(0)}, {ID: 2, Rect: rect(1)}, {ID: 3, Rect: rect(2)}}}
	// 1 left the scene, 2 is hidden, 3 stays on screen.
	away := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 2, Rect: rect(1), Hidden: true}, {ID: 3, Rect: rect(2)}}}
	if err := render(r, all, contents); err != nil {
		t.Fatal(err)
	}
	if err := render(r, away, contents); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1000, 0)
	for _, dt := range []time.Duration{0, hiddenTTL - time.Second} {
		if err := r.Trim(start.Add(dt)); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.shm) != 3 {
		t.Fatalf("freed before hiddenTTL: copies %d", len(r.shm))
	}
	trimSettled(t, r, start.Add(hiddenTTL))
	if _, ok := r.shm[shmKey{win: 2}]; ok {
		t.Fatal("hidden window's copy kept past hiddenTTL")
	}
	if len(r.shm) != 2 {
		t.Fatalf("only the hidden window goes: copies %d", len(r.shm))
	}
	trimSettled(t, r, start.Add(idleTTL))
	if _, ok := r.shm[shmKey{win: 1}]; ok || len(r.shm) != 1 {
		t.Fatalf("window out of the scene kept past idleTTL: %d copies", len(r.shm))
	}
	// Shown again: copied once more, and correct.
	if err := render(r, all, contents); err != nil {
		t.Fatal(err)
	}
	if got := readPixels(t, r).RGBAAt(20, 4); got != (color.RGBA{0, 255, 0, 255}) {
		t.Fatalf("returning window shows %v", got)
	}
}

// A visible wl_shm window that once allocated a second GPU buffer retires the
// idle slot once idleTTL passes, keeping bufs[0] populated with the live copy.
func TestTrimRetiresStaleSecondarySHMCopy(t *testing.T) {
	r := newTestRenderer(t, 32, 32)
	defer r.Close()
	a := solidContent(t, 16, 16, color.RGBA{255, 0, 0, 255})
	a.ID, a.Seq, a.Version = 1, 1, 1
	b := solidContent(t, 16, 16, color.RGBA{0, 255, 0, 255})
	b.ID, b.Seq, b.Version = 1, 2, 2
	scene := domain.Scene{Background: "#000000", Windows: []domain.SceneWindow{{ID: 1, Rect: domain.Rect{W: 16, H: 16}}}}

	if err := render(r, scene, map[domain.WindowID]domain.SurfaceContent{1: a}); err != nil {
		t.Fatal(err)
	}
	// Simulate an in-flight previous frame so shmCopyFor allocates bufs[1]:
	// the next frame is not submitted when the copy is picked, so no poll
	// reaches it, even on a GPU that already finished.
	s := r.shm[shmKey{win: 1}]
	if s == nil || s.bufs[0] == nil {
		t.Fatal("missing initial shm copy")
	}
	first, drawn := s.bufs[0], s.bufs[0].gpu.last
	first.gpu.last = r.frame + 1
	if err := render(r, scene, map[domain.WindowID]domain.SurfaceContent{1: b}); err != nil {
		t.Fatal(err)
	}
	first.gpu.last = drawn
	if s.bufs[0] == nil || s.bufs[1] == nil {
		t.Fatalf("expected both shm slots populated, got %v / %v", s.bufs[0] != nil, s.bufs[1] != nil)
	}

	start := time.Unix(2000, 0)
	if err := r.Trim(start); err != nil {
		t.Fatal(err)
	}
	// Keep drawing the settled window on a newer frame so only the old slot ages out.
	if err := render(r, scene, map[domain.WindowID]domain.SurfaceContent{1: b}); err != nil {
		t.Fatal(err)
	}
	trimSettled(t, r, start.Add(idleTTL))
	if s.bufs[0] == nil || s.bufs[1] != nil {
		t.Fatalf("expected stale secondary shm slot retired, got bufs[0]=%v bufs[1]=%v", s.bufs[0] != nil, s.bufs[1] != nil)
	}
	if got := readPixels(t, r).RGBAAt(4, 4); got != (color.RGBA{0, 255, 0, 255}) {
		t.Fatalf("active copy corrupted after trim: %v", got)
	}
}
