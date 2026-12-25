package vulkan

import (
	"image"
	"math"
	"os"
	"regexp"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestPositionHintGeometryDamageAllocations(t *testing.T) {
	for _, scale := range []float64{1, 1.5, 2} {
		r := &Renderer{width: int(640 * scale), height: int(480 * scale)}
		s := domain.Scene{OutputWidth: 640, OutputHeight: 480, Scale: scale, Border: domain.Border{Active: "#abcdef"}, PositionHint: domain.PositionHint{Opacity: 1, Workspaces: 2, Counts: [16]uint8{2, 1}, ActiveDot: 1, PourDots: [2]uint8{1, 1}}}
		dmg := newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height))
		draws := r.draws(s, nil, dmg)
		require.NotEmpty(t, draws)
		w := sceneWalk{scale: scale}
		b := s.PositionHint.Bounds(640, 480)
		want := w.physRect(b.X, b.Y, b.W, b.H)
		var area image.Rectangle
		for _, d := range draws {
			area = area.Union(image.Rect(int(d.pc.rect[0]), int(d.pc.rect[1]), int(d.pc.rect[2]), int(d.pc.rect[3])))
		}
		require.Equal(t, want, area)
		require.Zero(t, testing.AllocsPerRun(100, func() { r.draws(s, nil, dmg) }))
		old := s
		old.PositionHint = domain.PositionHint{}
		phys := func(b domain.Rect) image.Rectangle { return w.physRect(b.X, b.Y, b.W, b.H) }
		got, ok := sceneDelta(old, s, phys, r.width*r.height)
		require.True(t, ok)
		require.Equal(t, want, got)
		s.PositionHint.Opacity = 0.5
		got, ok = sceneDelta(old, s, phys, r.width*r.height)
		require.True(t, ok)
		require.Equal(t, want, got)
	}
}

func TestPositionHintDamageTransitions(t *testing.T) {
	base := domain.Scene{Scale: 1, OutputWidth: 640, OutputHeight: 480, PositionHint: domain.PositionHint{Opacity: 1, Workspaces: 2, Counts: [16]uint8{2, 1}}}
	phys := func(r domain.Rect) image.Rectangle { return image.Rect(r.X, r.Y, r.X+r.W, r.Y+r.H) }
	bounds := func(s domain.Scene) image.Rectangle {
		return phys(s.PositionHint.Bounds(s.OutputWidth, s.OutputHeight))
	}
	t.Run("disappear", func(t *testing.T) {
		cur := base
		cur.PositionHint = domain.PositionHint{}
		got, ok := sceneDelta(base, cur, phys, 640*480)
		require.True(t, ok)
		require.Equal(t, bounds(base), got)
	})
	t.Run("shape", func(t *testing.T) {
		cur := base
		cur.PositionHint.Workspaces = 3
		cur.PositionHint.Counts[2] = 4
		got, ok := sceneDelta(base, cur, phys, 640*480)
		require.True(t, ok)
		require.Equal(t, bounds(base).Union(bounds(cur)), got)
	})
	t.Run("fade", func(t *testing.T) {
		cur := base
		cur.PositionHint.Opacity = 0.5
		got, ok := sceneDelta(base, cur, phys, 640*480)
		require.True(t, ok)
		require.Equal(t, bounds(base), got)
	})
	t.Run("scale", func(t *testing.T) {
		cur := base
		cur.Scale = 2
		_, ok := sceneDelta(base, cur, phys, 640*480)
		require.False(t, ok, "scale change requires full target redraw; geometry scaling is checked separately")
	})
}

func TestPositionHintRoundedQuads(t *testing.T) {
	for _, scale := range []float64{1, 2} {
		r := &Renderer{width: int(640 * scale), height: int(480 * scale)}
		h := hintGrid(3, 2)
		s := domain.Scene{OutputWidth: 640, OutputHeight: 480, Scale: scale, PositionHint: h}
		dmg := newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height))
		draws := r.draws(s, nil, dmg)
		// The pill, every grey dot but the one under the white, then the
		// white over them.
		require.Len(t, draws, 1+5+1)
		w := sceneWalk{scale: scale}
		b := h.Bounds(640, 480)
		pill := w.physRect(b.X, b.Y, b.W, b.H)
		for i, d := range draws[:len(draws)-1] {
			require.NotZero(t, d.pc.misc[1]&flagRounded, "draw %d", i)
			require.Zero(t, d.pc.misc[1]&flagRing)
			require.Equal(t, roundRect(image.Rect(int(d.pc.rect[0]), int(d.pc.rect[1]), int(d.pc.rect[2]), int(d.pc.rect[3]))), d.round)
		}
		require.Equal(t, pill, image.Rect(int(draws[0].pc.rect[0]), int(draws[0].pc.rect[1]), int(draws[0].pc.rect[2]), int(draws[0].pc.rect[3])))
		require.Equal(t, float32(w.phys(domain.PositionHintRadius)), math.Float32frombits(draws[0].radii[0]))
		// The white (col 1, row 1) is drawn last, over the others, and
		// larger: a lone tail of the active radius.
		active := draws[len(draws)-1]
		require.NotZero(t, active.pc.misc[1]&flagDrop)
		require.Equal(t, float32(domain.PositionHintActiveDiameter/2*scale), active.pc.mapv[2])
		other := draws[1]
		require.Equal(t, float32(w.phys(domain.PositionHintDiameter)/2), math.Float32frombits(other.radii[0]))
	}
}

// The white resting on its dot is one drop draw, a lone tail of the active
// radius on the active cell, and that cell has no grey dot under it.
func TestPositionHintActiveDot(t *testing.T) {
	r := &Renderer{width: 640, height: 480}
	h := hintGrid(3, 1)
	h.ActiveDot, h.PourDots = 0, [2]uint8{}
	s := domain.Scene{OutputWidth: 640, OutputHeight: 480, Scale: 1, PositionHint: h}
	draws := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height)))
	require.Len(t, draws, 1+2+1)
	cx, cy := hintCenter(h, 640, 480, int(h.Active), 0)
	const rr = domain.PositionHintActiveDiameter / 2
	for _, d := range draws[1 : len(draws)-1] {
		require.False(t, image.Pt(int(cx), int(cy)).In(drawRect(d)), "no grey dot under the white")
	}
	active := draws[len(draws)-1].pc
	require.NotZero(t, active.misc[1]&flagDrop)
	require.Equal(t, [4]float32{1, 1, 1, 1}, active.color, "opaque white")
	require.Equal(t, [4]float32{float32(cx), float32(cy), rr, 0}, active.mapv, "tail")
	require.Zero(t, active.mapy[2], "no head")
	require.Zero(t, active.crop[2], "no fill")
	require.Zero(t, active.expand[0], "no neck")
}

// hintCenter is the logical center of a workspace's dot.
func hintCenter(h domain.PositionHint, w, ht, ws, dot int) (float64, float64) {
	col, row := ws, dot
	if h.Vertical {
		col, row = dot, ws
	}
	const step = domain.PositionHintDiameter + domain.PositionHintGap
	b := h.Bounds(w, ht)
	return float64(b.X+domain.PositionHintPadding+col*step) + domain.PositionHintDiameter/2.0,
		float64(b.Y+domain.PositionHintPadding+row*step) + domain.PositionHintDiameter/2.0
}

func drawRect(d draw) image.Rectangle {
	return image.Rect(int(d.pc.rect[0]), int(d.pc.rect[1]), int(d.pc.rect[2]), int(d.pc.rect[3]))
}

// A pouring white is one drop draw over both dots and the gap: its shape
// (tail, head, fill circle) in target pixels, along the workspace axis,
// from dot PourFrom (counted from the active one) to the next.
func TestPositionHintDropDraw(t *testing.T) {
	for _, tc := range []struct {
		name      string
		vertical  bool
		across    bool
		from, dir int8
		rows      [2]uint8
		scale     float64
	}{
		{"right", false, false, 0, 1, [2]uint8{}, 1},
		{"left", false, false, 0, -1, [2]uint8{}, 1},
		{"down", true, false, 0, 1, [2]uint8{}, 1},
		{"scaled", false, false, 0, 1, [2]uint8{}, 2},
		{"fractional scale", false, false, 0, 1, [2]uint8{}, 1.25},
		// After a switch the active dot is already the target.
		{"into the active from the left", false, false, -1, 1, [2]uint8{}, 1},
		{"into the active from the right", false, false, 1, -1, [2]uint8{}, 1},
		{"into the active from above", true, false, -1, 1, [2]uint8{}, 1},
		{"from a viewport into another", true, false, -1, 1, [2]uint8{1, 0}, 1},
		// A viewport change pours within the active row, left or right.
		{"viewport left", true, true, 0, -1, [2]uint8{1, 0}, 1},
		{"viewport right", true, true, 0, 1, [2]uint8{0, 1}, 1.25},
		// Each column's white sits on its own focused band.
		{"from a band into another", false, false, -1, 1, [2]uint8{1, 0}, 1},
		// A band change pours within the active column, up or down.
		{"band up", false, true, 0, -1, [2]uint8{1, 0}, 1},
		{"band down", false, true, 0, 1, [2]uint8{0, 1}, 1.25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Renderer{width: int(640 * tc.scale), height: int(480 * tc.scale)}
			h := hintGrid(3, 2)
			h.Vertical, h.ActiveDot, h.PourDots = tc.vertical, tc.rows[1], tc.rows
			h.Pour, h.PourFrom, h.PourDir, h.Across = 0.5, tc.from, tc.dir, tc.across
			s := domain.Scene{OutputWidth: 640, OutputHeight: 480, Scale: tc.scale, PositionHint: h}
			draws := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height)))
			require.Len(t, draws, 1+6+1, "a pouring white keeps every grey dot")
			dr := draws[len(draws)-1]
			require.NotZero(t, dr.pc.misc[1]&flagDrop)
			require.Equal(t, uint32(modeSolid), dr.pc.misc[0])
			require.Equal(t, [4]float32{1, 1, 1, 1}, dr.pc.color, "opaque white")
			ax, ay := hintCenter(h, 640, 480, int(h.Active)+int(tc.from), int(tc.rows[0]))
			bx, by := hintCenter(h, 640, 480, int(h.Active)+int(tc.from+tc.dir), int(tc.rows[1]))
			if tc.across {
				bx, by = hintCenter(h, 640, 480, int(h.Active)+int(tc.from), int(tc.rows[1]))
				if tc.vertical {
					require.Equal(t, ay, by, "a pour across stays in its workspace")
				} else {
					require.Equal(t, ax, bx, "a pour across stays in its workspace")
				}
			}
			at := func(f float64) (float32, float32) {
				return float32((ax + (bx-ax)*f) * tc.scale), float32((ay + (by-ay)*f) * tc.scale)
			}
			drop := domain.PositionHintDropAt(0.5)
			const rr = domain.PositionHintActiveDiameter / 2.0
			sc := float32(tc.scale)
			tx, ty := at(drop.Tail)
			hx, hy := at(drop.Head)
			// The fill circle stays inside the target dot, on the segment from
			// the source, on a diagonal too.
			seg := math.Hypot(bx-ax, by-ay)
			fx, fy := at(1 - drop.Fill/seg)
			require.LessOrEqual(t, drop.Fill+drop.FillR, rr+1e-9, "fill inside the target")
			require.InDeltaSlice(t, []float32{tx, ty, float32(drop.TailR) * sc}, dr.pc.mapv[:3], 1e-3, "tail")
			require.InDeltaSlice(t, []float32{hx, hy, float32(drop.HeadR) * sc}, dr.pc.mapy[:3], 1e-3, "head")
			require.InDeltaSlice(t, []float32{fx, fy, float32(drop.FillR) * sc}, dr.pc.crop[:3], 1e-3, "fill")
			require.InDelta(t, float32(drop.NeckR)*sc, dr.pc.expand[0], 1e-3, "neck")
			// The quad covers both dots, with room for the melted edge.
			quad := drawRect(dr)
			for _, p := range [][2]float64{{ax, ay}, {bx, by}} {
				dot := image.Rect(int(math.Floor((p[0]-rr)*tc.scale)), int(math.Floor((p[1]-rr)*tc.scale)), int(math.Ceil((p[0]+rr)*tc.scale)), int(math.Ceil((p[1]+rr)*tc.scale)))
				require.True(t, dot.Inset(-1).In(quad), "dot at %v in %v", p, quad)
			}
		})
	}
}

// At a fractional scale the white rests where a pour starts and where it
// lands: no subpixel jump at either end.
func TestPositionHintDropEndsMatchRest(t *testing.T) {
	const scale = 1.25
	r := &Renderer{width: 803, height: 600}
	drop := func(h domain.PositionHint) drawParameters {
		s := domain.Scene{OutputWidth: 642, OutputHeight: 480, Scale: scale, PositionHint: h}
		ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height)))
		return ds[len(ds)-1].pc
	}
	h := hintGrid(3, 1)
	h.PourDots = [2]uint8{}
	h.ActiveDot = 0
	rest := drop(h)
	require.NotZero(t, rest.mapv[0]-float32(math.Floor(float64(rest.mapv[0]))), "the center falls between pixels")
	// A pour from the active dot starts on the resting white...
	h.PourDir, h.Pour = 1, 1e-6
	start := drop(h)
	require.InDeltaSlice(t, rest.mapv[:3], start.mapv[:3], 1e-3)
	// ...and one into it lands on the resting white.
	h.PourFrom, h.PourDir, h.Pour = -1, 1, 1
	end := drop(h)
	require.InDeltaSlice(t, rest.mapv[:3], end.crop[:3], 1e-3)
}

// An oriented output moves the drop's centers with its quad, every circle
// staying inside it.
func TestPositionHintDropOrient(t *testing.T) {
	for transform := domain.BufferTransform(1); transform < 8; transform++ {
		r := &Renderer{width: 640, height: 480}
		h := hintGrid(3, 1)
		h.ActiveDot, h.PourDots, h.Pour, h.PourDir = 0, [2]uint8{}, 0.5, 1
		sw, sh := r.sceneSize(transform)
		s := domain.Scene{OutputWidth: sw, OutputHeight: sh, Scale: 1, Transform: transform, PositionHint: h}
		ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, sw, sh)))
		before := ds[len(ds)-1].pc
		r.orient(ds, transform)
		after := ds[len(ds)-1].pc
		quad := drawRect(ds[len(ds)-1])
		for _, c := range [][2][4]float32{{before.mapv, after.mapv}, {before.mapy, after.mapy}, {before.crop, after.crop}} {
			x, y := transform.ToBuffer(float64(c[0][0]), float64(c[0][1]), float64(sw), float64(sh))
			require.InDelta(t, x, float64(c[1][0]), 1e-3, "transform %d", transform)
			require.InDelta(t, y, float64(c[1][1]), 1e-3, "transform %d", transform)
			rad := c[1][2]
			require.Equal(t, c[0][2], rad, "radii keep")
			circle := image.Rect(int(math.Floor(float64(c[1][0]-rad))), int(math.Floor(float64(c[1][1]-rad))), int(math.Ceil(float64(c[1][0]+rad))), int(math.Ceil(float64(c[1][1]+rad))))
			require.True(t, circle.In(quad), "transform %d: circle %v in quad %v", transform, circle, quad)
		}
	}
}

func TestPositionHintRoundedOrient(t *testing.T) {
	r := &Renderer{width: 640, height: 480}
	s := domain.Scene{OutputWidth: 640, OutputHeight: 480, Scale: 1, PositionHint: hintGrid(2, 2)}
	dmg := newDamage(&target{}, s, image.Rect(0, 0, r.width, r.height))
	ds := r.draws(s, nil, dmg)
	ds = ds[:len(ds)-1]
	r.orient(ds, domain.BufferTransform(1))
	for _, d := range ds {
		require.Equal(t, roundRect(image.Rect(int(d.pc.rect[0]), int(d.pc.rect[1]), int(d.pc.rect[2]), int(d.pc.rect[3]))), d.round)
	}
}

func TestHintRoundDraws(t *testing.T) {
	bounds := image.Rect(0, 0, 100, 100)
	for _, tc := range []struct {
		name       string
		rect       image.Rectangle
		radius     int
		wantDraws  int
		wantRadius float32
	}{
		{"inside", image.Rect(10, 10, 50, 40), 6, 1, 6},
		{"clipped fully off output", image.Rect(200, 200, 240, 230), 6, 0, 0},
		{"clipped by bounds", image.Rect(90, 90, 130, 130), 6, 1, 6},
		{"tiny pill clamps the radius", image.Rect(10, 10, 16, 14), 100, 1, 2},
		{"zero radius is a plain fill", image.Rect(10, 10, 50, 40), 0, 1, 0},
		{"negative radius is a plain fill", image.Rect(10, 10, 50, 40), -3, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := sceneWalk{r: &Renderer{width: 100, height: 100}, alpha: 1, bounds: bounds}
			w.hintRound(tc.rect, tc.radius, [3]uint8{1, 2, 3})
			require.Len(t, w.draws, tc.wantDraws)
			for _, d := range w.draws {
				if tc.wantRadius == 0 {
					require.Zero(t, d.pc.misc[1]&flagRounded)
					continue
				}
				require.NotZero(t, d.pc.misc[1]&flagRounded)
				require.Equal(t, roundRect(tc.rect), d.round, "the clip is the requested rect")
				require.Equal(t, tc.wantRadius, math.Float32frombits(d.radii[0]))
			}
		})
	}
}

func TestPositionHintRoundedRotatedOrient(t *testing.T) {
	for transform := domain.BufferTransform(1); transform < 8; transform++ {
		r := &Renderer{width: 640, height: 480}
		sw, sh := r.sceneSize(transform)
		s := domain.Scene{OutputWidth: sw, OutputHeight: sh, Scale: 1, Transform: transform, PositionHint: hintGrid(2, 2)}
		ds := r.draws(s, nil, newDamage(&target{}, s, image.Rect(0, 0, sw, sh)))
		// The pill and the grey dots; the white is a drop (TestPositionHintDropOrient).
		require.Len(t, ds, 1+3+1)
		ds = ds[:len(ds)-1]
		sceneRects := make([]image.Rectangle, len(ds))
		for i, d := range ds {
			sceneRects[i] = drawRect(d)
		}
		r.orient(ds, transform)
		for i, d := range ds {
			want := transform.RectToBuffer(sceneRects[i], sw, sh)
			require.Equal(t, roundRect(want), d.round, "transform %d draw %d", transform, i)
			require.NotZero(t, d.pc.misc[1]&flagRounded)
		}
	}
}

// On the GPU the pouring white is one connected white shape from the source
// dot to the target across the gap, and the target fills as it pours: the
// white crosses the gap's middle mid-pour, and covers the target's center
// by the end.
func TestPositionHintDropPixels(t *testing.T) {
	const step = domain.PositionHintDiameter + domain.PositionHintGap
	r := newTestRenderer(t, 200, 100)
	h := hintGrid(2, 1)
	h.Active, h.ActiveDot, h.PourDots, h.PourDir = 0, 0, [2]uint8{}, 1
	b := h.Bounds(200, 100)
	ax := b.X + domain.PositionHintPadding + domain.PositionHintDiameter/2
	cy := b.Y + domain.PositionHintPadding + domain.PositionHintDiameter/2
	white := func(x int) bool {
		c := readPixels(t, r).RGBAAt(x, cy)
		return c.R > 240 && c.G > 240 && c.B > 240
	}
	shot := func(pour float32) {
		h.Pour = pour
		if err := render(r, domain.Scene{OutputWidth: 200, OutputHeight: 100, Scale: 1, PositionHint: h}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Mid-pour: white all along the axis from the source to the target.
	shot(0.45)
	for x := ax; x <= ax+step; x++ {
		require.True(t, white(x), "gap at x=%d (source %d, target %d)", x, ax, ax+step)
	}
	// Late: the source is drained, the target is full.
	shot(0.97)
	require.False(t, white(ax-domain.PositionHintActiveDiameter/2+1), "source drained")
	require.True(t, white(ax+step), "target filled")
}

// The SDR and HDR compose shaders draw the same drop: TestPositionHintDropPixels
// renders the SDR one only.
func TestPositionHintDropShaderParity(t *testing.T) {
	funcs := regexp.MustCompile(`(?ms)^float (smin|dropCoverage)\(.*?^}`)
	var got [2][]string
	for i, name := range []string{"shaders/compose.frag", "shaders/compose_hdr.frag"} {
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		got[i] = funcs.FindAllString(string(src), -1)
		require.Len(t, got[i], 2, name)
	}
	require.Equal(t, got[0], got[1])
}
