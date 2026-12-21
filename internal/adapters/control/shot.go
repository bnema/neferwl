package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sync"

	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// Shot is a file capture and, when requested, its PNG bytes (JSON base64).
type Shot struct {
	Output string `json:"output"`
	Path   string `json:"path"`
	Seq    uint64 `json:"seq"`
	PNG    []byte `json:"png,omitempty"`
}

// Shooter serializes captures and owns their destinations until CaptureDone.
// Its done channel must be dedicated to control captures. Cancellation retains
// an admitted mapping until the completion owner reaps its matching completion.
type Shooter struct {
	requests  chan<- domain.CaptureRequest
	done      <-chan domain.CaptureDone
	dir       string
	token     chan struct{}
	next      uint64
	orphans   map[uint64][]byte
	updates   chan shotUpdate
	stop      chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
	// startOnce starts reap on the first shot, or marks it stopped when close
	// comes first.
	startOnce sync.Once
	// security, when set, is sampled after each capture and before the files
	// are returned: a shot taken as the session locked is dropped.
	security ports.SessionSecurity
}

// errShotLocked: the session became protected while a shot was being taken.
var errShotLocked = errors.New("session locked")

func (s *Shooter) protected() bool {
	return s.security != nil && s.security.Snapshot().Protected
}

// NewShooter writes into dir; each shot's pixel size comes from core.
// The control server owns its completion goroutine, started by the first
// shot, and stops it on Close.
func NewShooter(requests chan<- domain.CaptureRequest, done <-chan domain.CaptureDone, dir string) *Shooter {
	s := &Shooter{requests: requests, done: done, dir: dir, token: make(chan struct{}, 1), orphans: make(map[uint64][]byte), updates: make(chan shotUpdate), stop: make(chan struct{}), stopped: make(chan struct{})}
	return s
}

type shotUpdate struct {
	id      uint64
	pixels  []byte
	reply   chan domain.CaptureDone
	abandon bool
}

// close stops completion ownership. Still-inflight mappings remain mapped;
// the kernel releases them when the session process exits.
func (s *Shooter) close() {
	s.closeOnce.Do(func() { close(s.stop) })
	s.startOnce.Do(func() { close(s.stopped) })
	<-s.stopped
}

func (s *Shooter) update(u shotUpdate) {
	select {
	case s.updates <- u:
	case <-s.stopped:
	}
}

func (s *Shooter) reap() {
	defer close(s.stopped)
	pending := make(map[uint64]shotUpdate)
	completed := make(map[uint64]bool)
	unmap := func(id uint64, pixels []byte) {
		if err := unix.Munmap(pixels); err != nil {
			log := logging.For(context.Background(), "control")
			log.Warn().Err(err).Uint64("capture", id).Msg("unmap orphaned capture")
		}
		delete(s.orphans, id)
	}
	for {
		select {
		case <-s.stop:
			return
		case u := <-s.updates:
			if u.reply != nil {
				pending[u.id] = u
			} else if u.abandon {
				q := pending[u.id]
				if completed[u.id] {
					unmap(u.id, q.pixels)
					delete(pending, u.id)
					delete(completed, u.id)
				} else {
					s.orphans[u.id] = q.pixels
				}
			} else {
				delete(pending, u.id)
				delete(completed, u.id)
			}
		case d, open := <-s.done:
			if !open {
				return
			}
			q, ok := pending[d.ID]
			if !ok || completed[d.ID] {
				continue
			}
			if pixels, abandoned := s.orphans[d.ID]; abandoned {
				unmap(d.ID, pixels)
				delete(pending, d.ID)
			} else {
				completed[d.ID] = true
				q.reply <- d
			}
		}
	}
}

// Shoot captures presented scenes to private PNG files. Raw single shots are
// unsupported; raw PQ remains available through the every-frame writer.
func (s *Shooter) Shoot(ctx context.Context, shots []domain.ShotRequest, inline bool) ([]Shot, error) {
	s.startOnce.Do(func() { go s.reap() })
	select {
	case s.token <- struct{}{}:
		defer func() { <-s.token }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.stopped:
		return nil, errors.New("control capture completion owner stopped")
	}
	for _, q := range shots {
		if q.Raw {
			return nil, errors.New("raw shots need --every-frame")
		}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	var results []Shot
	// locked drops what was written for this request and refuses it.
	locked := func(extra ...error) ([]Shot, error) {
		errs := append([]error{errShotLocked}, extra...)
		for _, shot := range results {
			if err := os.Remove(shot.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		return nil, errors.Join(errs...)
	}
	for _, q := range shots {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		w, h := q.Width, q.Height
		const maxBytes = 512 * 1024 * 1024
		if w <= 0 || h <= 0 || w > maxBytes/4 || h > maxBytes/(w*4) {
			return results, fmt.Errorf("invalid or unknown shot output %q", q.Output)
		}
		if !domain.ValidOutputName(q.Output) {
			return results, fmt.Errorf("invalid shot output name %q", q.Output)
		}
		pixels, err := unix.Mmap(-1, 0, w*h*4, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			return results, err
		}
		s.next++
		id := ports.CaptureIDControl | s.next
		completion := make(chan domain.CaptureDone, 1)
		s.update(shotUpdate{id: id, pixels: pixels, reply: completion})
		request := domain.CaptureRequest{ID: id, Output: q.Output, MinSeq: q.MinSeq, Region: image.Rect(0, 0, w, h), Mapped: pixels, Width: w, Height: h, Stride: w * 4, Format: 1}
		select {
		case s.requests <- request:
		case <-s.stopped:
			return results, errors.Join(errors.New("control capture completion owner stopped"), unix.Munmap(pixels))
		case <-ctx.Done():
			s.update(shotUpdate{id: id})
			return results, errors.Join(ctx.Err(), unix.Munmap(pixels))
		}
		completed := false
		for !completed {
			select {
			case done := <-completion:
				s.update(shotUpdate{id: id})
				completed = true
				if done.Err != nil {
					return results, fmt.Errorf("capture %s: %w", q.Output, errors.Join(done.Err, unix.Munmap(pixels)))
				}
			case <-s.stopped:
				return results, errors.New("control capture completion owner stopped")
			case <-ctx.Done():
				s.update(shotUpdate{id: id, abandon: true})
				return results, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return results, errors.Join(err, unix.Munmap(pixels))
		}
		if s.protected() {
			return locked(unix.Munmap(pixels))
		}
		// CaptureFrame.Read writes opaque little-endian XRGB (BGRA bytes):
		// swap to RGBA in the private mapping and encode it in place.
		for i := 0; i < len(pixels); i += 4 {
			pixels[i], pixels[i+2], pixels[i+3] = pixels[i+2], pixels[i], 255
		}
		img := &image.NRGBA{Pix: pixels, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
		if err := ctx.Err(); err != nil {
			return results, errors.Join(err, unix.Munmap(pixels))
		}
		var encoded bytes.Buffer
		err = errors.Join(shotPNG.Encode(shotContextWriter{ctx: ctx, buffer: &encoded}, img), unix.Munmap(pixels))
		if err != nil {
			return results, err
		}
		path := filepath.Join(s.dir, fmt.Sprintf("%d-%s.png", q.MinSeq, q.Output))
		f, err := os.CreateTemp(s.dir, ".shot-*.png")
		if err != nil {
			return results, err
		}
		_, writeErr := f.Write(encoded.Bytes())
		closeErr := f.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return results, errors.Join(err, os.Remove(f.Name()))
		}
		if err := ctx.Err(); err != nil {
			return results, errors.Join(err, os.Remove(f.Name()))
		}
		if err := os.Rename(f.Name(), path); err != nil {
			return results, errors.Join(err, os.Remove(f.Name()))
		}
		shot := Shot{Output: q.Output, Path: path, Seq: q.MinSeq}
		if inline {
			shot.PNG = encoded.Bytes()
		}
		results = append(results, shot)
		if s.protected() {
			return locked()
		}
	}
	return results, nil
}

// shotContextWriter stops PNG encoding at the next write after cancellation.
// It keeps the encoded bytes in the caller's buffer without another copy.
type shotContextWriter struct {
	ctx    context.Context
	buffer *bytes.Buffer
}

func (w shotContextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.buffer.Write(p)
}

// shotPNG matches the headless frame writer: fast compression, pooled
// encoder buffers.
var shotPNG = png.Encoder{CompressionLevel: png.BestSpeed, BufferPool: new(pngBuffers)}

// pngBuffers is a png.EncoderBufferPool.
type pngBuffers struct{ pool sync.Pool }

func (p *pngBuffers) Get() *png.EncoderBuffer {
	b, _ := p.pool.Get().(*png.EncoderBuffer)
	return b
}

func (p *pngBuffers) Put(b *png.EncoderBuffer) { p.pool.Put(b) }
