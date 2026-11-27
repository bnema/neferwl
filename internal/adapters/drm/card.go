package drm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/fdwait"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
)

// Card is one DRM device and the outputs it drives. Scan finds connected
// connectors; each gets its own Output (CRTC, planes, cursor) run by one
// goroutine. One reader goroutine reads commit events for all of them
// and hands each to its output by CRTC.
type Card struct {
	alloc           imageAllocator
	allocMu         sync.Mutex
	fd              int
	info            domain.GPUInfo
	dev             CardDevices
	rendererOptions domain.RendererOptions
	want            Want
	log             zerowrap.Logger
	// renderLog carries the render component: direct scanout and overlay
	// decisions belong to the render path, not to KMS bookkeeping.
	renderLog zerowrap.Logger
	crtcs     []uint32
	// scanoutFormats are read once by OpenCard.
	scanoutFormats []domain.DMABufFormat
	// outputs by connector name; owned by the goroutine that calls Scan.
	outputs map[string]*Output
	// edidBlobs are the EDID blob IDs whose sysfs EDID matched each running
	// output's monitor; owned by the goroutine that calls Scan.
	edidBlobs map[string]uint32
	// swaps are running outputs whose connector Scan found holding another
	// monitor, until Release: their EDID is not read again.
	swaps map[string]bool
	// identified are monitors read for running outputs opened without a
	// readable EDID, until Release: later reads compare against them.
	identified map[string]Monitor
	// monitors reads connector EDIDs (nil: sysfs).
	monitors monitorReader
	// offWarned: connectors whose multi-GPU off warning was logged; owned
	// by the goroutine that calls Scan (app's DRM backend loop).
	offWarned map[string]bool
	leasable  map[string]connector
	leases    map[uint32]leaseRecord
	finished  []uint32
	flips     map[uint32]chan flipEvent // by CRTC; set before the reader starts
	k         kms
	// taken are planes driven by an output, by plane ID.
	taken map[uint32]bool
	// async is DRM_CAP_ATOMIC_ASYNC_PAGE_FLIP.
	async bool
	// cpuFences: commits wait for fences on the CPU instead of IN_FENCE_FD
	// (the driver mishandles it, see fencegate.go).
	cpuFences bool
	// serials numbers the commits of every output (event userData).
	serials atomic.Uint64
	// formats receives each output's direct scanout formats (nil: none
	// sent); set before the first Scan.
	formats chan<- domain.OutputFormats
}

// OpenCard turns on atomic modesetting and reads the card's CRTCs. fd
// stays owned by the caller. A card without atomic KMS is refused. log
// carries the drm component and renderLog the render component.
func OpenCard(fd int, info domain.GPUInfo, dev CardDevices, want Want, log, renderLog zerowrap.Logger) (*Card, error) {
	path := info.Path
	if err := enableAtomic(fd); err != nil {
		return nil, fmt.Errorf("drm: atomic modesetting unsupported by %s: %w", path, err)
	}
	// Before any plane or property read: the property set depends on it.
	if err := enableColorPipeline(fd); err != nil {
		log.Info().Err(err).Str("card", path).Msg("plane colour pipelines unavailable")
	}
	crtcs, _, err := resources(fd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	flips := make(map[uint32]chan flipEvent, len(crtcs))
	for _, c := range crtcs {
		flips[c] = make(chan flipEvent, 4)
	}
	k := kmsDevice{fd: fd, gemMu: &sync.Mutex{}, modifiers: hasCap(fd, capAddFB2Modifiers)}
	alloc, err := openGBM(fd)
	if err != nil {
		log.Info().Err(err).Str("card", path).Msg("GBM unavailable; the renderer allocates the output images")
	}
	card := &Card{alloc: alloc, fd: fd, info: info, dev: dev, want: want, log: log, renderLog: renderLog, crtcs: crtcs, outputs: map[string]*Output{}, edidBlobs: map[string]uint32{}, swaps: map[string]bool{}, identified: map[string]Monitor{}, leasable: map[string]connector{}, leases: map[uint32]leaseRecord{}, flips: flips, k: k, taken: map[uint32]bool{}, async: hasCap(fd, capAtomicAsync), cpuFences: fenceGate(fd, log)}
	card.scanoutFormats = allPlaneFormats(k)
	return card, nil
}

// allPlaneFormats is the union of every plane's IN_FORMATS (deduplicated,
// in plane order); planes that cannot be read are skipped.
func allPlaneFormats(k kms) []domain.DMABufFormat {
	res, err := k.planes()
	if err != nil {
		return nil
	}
	seen := map[domain.DMABufFormat]bool{}
	var out []domain.DMABufFormat
	for _, r := range res {
		props, err := k.objProps(r.id, objPlane)
		if err != nil {
			continue
		}
		for _, f := range planeFormats(k, props, r.formats) {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// ScanoutFormats is the union of every plane's IN_FORMATS, read by OpenCard:
// the formats a client can allocate for this card's display engine.
func (c *Card) ScanoutFormats() []domain.DMABufFormat { return c.scanoutFormats }

// Path is the device path, e.g. /dev/dri/card1.
func (c *Card) Path() string { return c.info.Path }

// Device is the card's dev_t, the KMS device clients allocate scanout
// buffers for (0 when unknown).
func (c *Card) Device() uint64 {
	var st unix.Stat_t
	if unix.Fstat(c.fd, &st) != nil {
		return 0
	}
	return st.Rdev
}

// SetFormats sets where outputs report their direct scanout formats.
// Call before the first Scan.
func (c *Card) SetFormats(ch chan<- domain.OutputFormats) { c.formats = ch }

// SetWant replaces the connector config; the next Scan applies it.
func (c *Card) SetWant(w Want) {
	c.want = w
}

// ScanResult lists the output changes found by Scan.
type ScanResult struct {
	// Added are outputs to start: newly connected, or reopened after Release.
	Added []*Output
	// Removed are outputs to stop because they are gone (disconnected or
	// disabled).
	Removed []string
	// Replaced are outputs to stop and reopen for the same monitor: a new
	// mode, new HDR settings, or an EDID that was unreadable at open.
	Replaced []string
	// Swapped are outputs whose connector now has another monitor. Stop
	// them as removed, then scan again to open the new monitor.
	Swapped []string
}

// Scan compares connectors with the outputs driven now. A stopped output
// must be closed by its goroutine before its CRTC is reused: call Release.
func (c *Card) Scan() (ScanResult, error) {
	var r ScanResult
	_, ids, err := c.k.resources()
	if err != nil {
		return r, err
	}
	seen := map[string]bool{}
	available := map[string]connector{}
	for _, id := range ids {
		conn, err := c.k.connector(id)
		if err != nil {
			c.log.Warn().Err(err).Uint32("connector", id).Msg("read connector")
			continue
		}
		if conn.nonDesktop && conn.connected {
			available[conn.name] = conn
			continue
		}
		if !c.want.usable(conn) {
			continue
		}
		if c.dev.Local != nil && c.dev.Mode == domain.MultiGPUOff {
			if !c.offWarned[conn.name] {
				if c.offWarned == nil {
					c.offWarned = map[string]bool{}
				}
				c.offWarned[conn.name] = true
				c.log.Warn().Str("card", c.info.Path).Str("render_card", c.dev.RenderCard).Str("connector", conn.name).Str("multi_gpu", "off").Msg("cross-GPU output disabled")
			}
			continue
		}
		seen[conn.name] = true
		mode := c.want.pickMode(conn)
		if o := c.outputs[conn.name]; o != nil {
			switch c.checkMonitor(o, conn) {
			case monitorSwapped:
				r.Swapped = append(r.Swapped, conn.name)
				continue
			case monitorIdentified:
				r.Replaced = append(r.Replaced, conn.name)
				continue
			}
			if !outputNeedsRestart(o, mode, c.want.HDR[conn.name]) {
				o.updateExpansionPeak(c.want.HDR[conn.name].ExpansionPeakNits)
				continue
			}
			r.Replaced = append(r.Replaced, conn.name)
			continue
		}
		o, err := c.open(conn, mode)
		if err != nil {
			c.log.Warn().Err(err).Str("connector", conn.name).Msg("output unusable")
			continue
		}
		c.outputs[conn.name] = o
		c.edidBlobs[conn.name] = conn.edidBlob
		r.Added = append(r.Added, o)
	}
	for id, lease := range c.leases {
		for _, name := range lease.names {
			if _, ok := available[name]; !ok {
				if err := c.Revoke(id); err != nil {
					c.log.Warn().Err(err).Uint32("lease", id).Msg("revoke disconnected lease")
				} else {
					c.finished = append(c.finished, id)
				}
				break
			}
		}
	}
	c.leasable = available
	for name := range c.outputs {
		if !seen[name] {
			r.Removed = append(r.Removed, name)
		}
	}
	slices.Sort(r.Removed)
	slices.Sort(r.Replaced)
	slices.Sort(r.Swapped)
	return r, nil
}

// monitorCheck is how the monitor on a running output's connector compares
// with the one the output opened.
type monitorCheck int

const (
	monitorSame monitorCheck = iota
	// monitorIdentified: the EDID was unreadable at open and reads now.
	monitorIdentified
	// monitorSwapped: another monitor took the connector.
	monitorSwapped
)

// checkMonitor reads the connector's EDID again only when its KMS blob
// changed, or when the output opened without a readable EDID. A failed read
// keeps the running output: only two valid, different fingerprints are a swap.
// A failed read is retried by a later Scan (hotplug or config apply); none is
// scheduled here. A swap stands until Release. An identified monitor stays
// a restart until Release, unless another read finds a different monitor.
func (c *Card) checkMonitor(o *Output, conn connector) monitorCheck {
	if c.swaps[conn.name] {
		return monitorSwapped
	}
	known, identified := c.identified[conn.name]
	if !identified {
		known = o.monitor
	}
	read := known.EDIDID == ""
	if conn.edidBlob != 0 {
		if prev, ok := c.edidBlobs[conn.name]; !ok || prev != conn.edidBlob {
			read = true
		}
	}
	if !read {
		if identified {
			return monitorIdentified
		}
		return monitorSame
	}
	now := c.readMonitor(conn.name)
	check := compareMonitors(known, now)
	if identified && check == monitorSame {
		check = monitorIdentified
	}
	if check != monitorSwapped && now.EDIDID != "" && conn.edidBlob != 0 {
		// Record the blob only once a valid EDID matched it: after a
		// failed read, the next Scan reads again.
		c.edidBlobs[conn.name] = conn.edidBlob
	}
	switch check {
	case monitorSwapped:
		c.swaps[conn.name] = true
		delete(c.identified, conn.name)
		c.log.Info().Str("connector", conn.name).Msg("output monitor changed")
		// Serial and EDID identity name one physical monitor: debug only.
		c.log.Debug().Str("connector", conn.name).Str("old_serial", known.Serial).Str("old_edid_id", known.EDIDID).Str("serial", now.Serial).Str("edid_id", now.EDIDID).Msg("output monitor identity")
	case monitorIdentified:
		if !identified {
			c.identified[conn.name] = now
			c.log.Info().Str("connector", conn.name).Msg("output EDID readable")
			c.log.Debug().Str("connector", conn.name).Str("serial", now.Serial).Str("edid_id", now.EDIDID).Msg("output monitor identity")
		}
	}
	return check
}

// compareMonitors compares an output's monitor with a fresh read. A fresh
// read without an EDID fingerprint is a transient failure, never a change.
func compareMonitors(old, now Monitor) monitorCheck {
	if now.EDIDID == "" || now.EDIDHash == "" {
		return monitorSame
	}
	if old.EDIDID == "" || old.EDIDHash == "" {
		return monitorIdentified
	}
	if old.EDIDID != now.EDIDID || old.EDIDHash != now.EDIDHash {
		return monitorSwapped
	}
	return monitorSame
}

// ConnectedHeads inventories physical connectors independently of the desired
// enabled state. The caller owns Scan and must invoke this on the same goroutine.
func (c *Card) ConnectedHeads() ([]domain.OutputHead, error) {
	_, ids, err := c.k.resources()
	if err != nil {
		return nil, err
	}
	var heads []domain.OutputHead
	for _, id := range ids {
		conn, err := c.k.connector(id)
		if err != nil {
			c.log.Warn().Err(err).Uint32("connector", id).Msg("read connector for inventory")
			continue
		}
		if !conn.connected || conn.nonDesktop || len(conn.modes) == 0 {
			continue
		}
		var h domain.OutputHead
		if o := c.outputs[conn.name]; o != nil {
			// A running output read its EDID when it started.
			h.Info = o.Info()
			m := domain.OutputMode{Width: o.Width(), Height: o.Height(), RefreshMilli: o.mode.refreshMilli()}
			h.Current = &m
			h.Enabled = true
		} else {
			monitor := c.readMonitor(conn.name)
			h.Info = domain.OutputInfo{Name: conn.name, Make: monitor.Make, Model: monitor.Model, Serial: monitor.Serial, EDIDID: monitor.EDIDID, EDIDHash: monitor.EDIDHash, PhysicalW: conn.mmW, PhysicalH: conn.mmH}
			if h.Info.Make == "Unknown" {
				h.Info.Make = ""
			}
			if h.Info.Model == "Unknown" {
				h.Info.Model = ""
			}
		}
		for _, m := range conn.modes {
			h.Modes = append(h.Modes, domain.OutputMode{Width: int(m.HDisplay), Height: int(m.VDisplay), RefreshMilli: m.refreshMilli(), Preferred: m.Type&modeTypePrefered != 0})
		}
		heads = append(heads, h)
	}
	return heads, nil
}

// readMonitor reads the monitor identity of a connector of this card.
func (c *Card) readMonitor(connector string) Monitor {
	if c.monitors == nil {
		return readMonitor(c.info.Path, connector)
	}
	return c.monitors.read(c.info.Path, connector)
}

// Release forgets an output closed by its goroutine, freeing its CRTC and
// planes for the next Scan.
func (c *Card) Release(name string) {
	if o := c.outputs[name]; o != nil {
		for _, p := range o.owned() {
			delete(c.taken, p.id)
		}
	}
	delete(c.outputs, name)
	delete(c.edidBlobs, name)
	delete(c.swaps, name)
	delete(c.identified, name)
}

// Outputs returns the driven outputs.
func (c *Card) Outputs() []*Output {
	out := make([]*Output, 0, len(c.outputs))
	for _, o := range c.outputs {
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b *Output) int {
		if a.conn.name < b.conn.name {
			return -1
		}
		return 1
	})
	return out
}

func (c *Card) open(conn connector, mode modeInfo) (*Output, error) {
	used := map[uint32]bool{}
	for _, o := range c.outputs {
		used[o.crtc] = true
	}
	for _, lease := range c.leases {
		for _, crtc := range lease.crtcs {
			used[crtc] = true
		}
	}
	crtc, err := c.k.pickCrtc(conn, c.crtcs, used)
	if err != nil {
		return nil, err
	}
	o, err := newOutput(c, conn, mode, crtc)
	if err != nil {
		return nil, err
	}
	for _, p := range o.owned() {
		c.taken[p.id] = true
	}
	return o, nil
}

// ReadEvents reads commit events until ctx ends and routes them to the
// output of their CRTC. Run it once per card. An event is never dropped:
// the output owes it a pending commit.
func (c *Card) ReadEvents(ctx context.Context) (err error) {
	waiter, err := fdwait.New()
	if err != nil {
		return fmt.Errorf("drm event waiter: %w", err)
	}
	defer func() { err = errors.Join(err, waiter.Close()) }()
	waiter.StopOn(ctx)
	if err := waiter.Pin(int32(c.fd)); err != nil {
		return fmt.Errorf("drm event waiter: %w", err)
	}
	buf := make([]byte, 1024)
	var events []flipEvent // reused by every read
	fds := []unix.PollFd{{Fd: int32(c.fd), Events: unix.POLLIN}}
	for ctx.Err() == nil {
		n, err := waiter.Poll(fds, -1)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("drm poll: %w", err)
		}
		if n <= 0 {
			continue
		}
		m, err := unix.Read(c.fd, buf)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
				continue
			}
			return fmt.Errorf("drm read: %w", err)
		}
		events = parseFlips(events[:0], buf[:m])
		for _, ev := range events {
			ch := c.flips[ev.crtc]
			if ch == nil {
				continue
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return nil
			}
		}
	}
	return nil
}

// outputNeedsRestart applies the same replacement path to mode and HDR
// configuration changes; Release drops the old output before reopening it.
func outputNeedsRestart(o *Output, mode modeInfo, settings domain.OutputHDRSettings) bool {
	settings = settings.Normalized()
	// ExpansionPeakNits affects composition and reported caps, not KMS state.
	// Its live update is delivered to the owner instead of replacing the output.
	return o.mode != mode || o.hdr.settings.Enabled != settings.Enabled || o.hdr.settings.SDRBrightness != settings.SDRBrightness
}

// Close releases the shared allocator after all outputs have closed.
func (c *Card) Close() {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	if c.alloc != nil {
		c.alloc.close()
		c.alloc = nil
	}
}

func (c *Card) allocate(w, h int, format uint32, modifiers []uint64) (imageBuffer, error) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	if c.alloc == nil {
		return nil, errors.New("GBM unavailable")
	}
	return c.alloc.create(w, h, format, modifiers)
}

func (c *Card) imageDMABuf(img imageBuffer) (domain.DMABuf, error) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	return img.dmabuf()
}

func (c *Card) freeImage(img imageBuffer) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	img.close()
}

// SetRendererOptions sets output renderer options before outputs are started.
func (c *Card) SetRendererOptions(o domain.RendererOptions) { c.rendererOptions = o }

// SetRender replaces the render device. Call only while no output of this card is running.
func (c *Card) SetRender(dev ports.RenderDevice) { c.dev.Render = dev }
