package overlaydraw

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/stretchr/testify/require"
)

func helpContent(sections, rows int) *domain.HelpContent {
	c := &domain.HelpContent{Title: "Shortcuts", Note: "⌘ = Super", Footer: "⌘⇧ ? or Esc to close"}
	for s := range sections {
		sec := domain.HelpSection{Title: fmt.Sprintf("SECTION %d", s)}
		for r := range rows {
			sec.Rows = append(sec.Rows, domain.HelpRow{Keys: fmt.Sprintf("⌘⌃⌥⇧ %d", r), Action: "action"})
		}
		c.Sections = append(c.Sections, sec)
	}
	return c
}

func helpStyle() Style {
	bg, fg := Colors("", "#1c1c1c", "")
	return Style{FontPx: 13, Background: bg, Foreground: fg}
}

func TestHelpDraw(t *testing.T) {
	var h Help
	c := helpContent(4, 4)
	pix, w, ht := h.Draw(c, 4096, 4096, helpStyle())
	require.Positive(t, w)
	require.Positive(t, ht)
	require.Len(t, pix, w*ht*4)
	require.Zero(t, pix[3], "rounded corner")
	if mid := (ht/2*w + w/2) * 4; pix[mid+3] == 0 {
		t.Fatal("transparent middle")
	}
	saved := bytes.Clone(pix)
	again, ww, hh := h.Draw(c, 4096, 4096, helpStyle())
	if ww != w || hh != ht || !bytes.Equal(saved, again) || &pix[0] != &again[0] {
		t.Fatal("redraw changed pixels, size or storage")
	}
	// Each symbol is drawn as a shape in its cell: the cell is not plain
	// background. Same text otherwise, so the geometry does not move.
	var blank Help
	for _, r := range []rune{domain.HelpCmd, domain.HelpShift, domain.HelpCtrl, domain.HelpAlt} {
		sym := &domain.HelpContent{Sections: []domain.HelpSection{{Title: "S", Rows: []domain.HelpRow{{Keys: string(r), Action: "a"}}}}}
		b, bw, bh := blank.Draw(sym, 4096, 4096, helpStyle())
		require.NotNil(t, b)
		mt := blank.metrics()
		y0 := mt.pad + mt.headH + blank.lineH
		bg := b[(y0*bw+mt.pad)*4 : (y0*bw+mt.pad)*4+4]
		inked := false
		for y := y0; y < min(y0+blank.lineH, bh); y++ {
			for x := mt.pad; x < mt.pad+blank.sym; x++ {
				inked = inked || !bytes.Equal(b[(y*bw+x)*4:(y*bw+x)*4+4], bg)
			}
		}
		require.True(t, inked, "symbol %q drew nothing", r)
	}
}

func TestHelpDrawColumnsAndLimits(t *testing.T) {
	var h Help
	c := helpContent(8, 6)
	_, w1, h1 := h.Draw(c, 300, 4096, helpStyle())
	_, w2, h2 := h.Draw(c, 4096, 4096, helpStyle())
	if w2 <= w1 || h2 >= h1 {
		t.Fatalf("wide output did not use columns: %dx%d then %dx%d", w1, h1, w2, h2)
	}
	if h2 > w2 {
		t.Fatalf("columns left the sheet taller than wide: %dx%d", w2, h2)
	}
	for _, limit := range [][2]int{{100, 80}, {1, 1}, {300, 4096}} {
		pix, w, ht := h.Draw(c, limit[0], limit[1], helpStyle())
		if w > limit[0] || ht > limit[1] || len(pix) != w*ht*4 {
			t.Fatalf("limit %v: %dx%d", limit, w, ht)
		}
	}
	for _, bad := range []struct {
		c    *domain.HelpContent
		w, h int
	}{{nil, 100, 100}, {c, 0, 100}, {c, 100, 0}} {
		if pix, w, ht := h.Draw(bad.c, bad.w, bad.h, helpStyle()); pix != nil || w != 0 || ht != 0 {
			t.Fatal("drew without content or room")
		}
	}
}

func helpRowsOf(sections ...int) []domain.HelpSection {
	var out []domain.HelpSection
	for i, n := range sections {
		out = append(out, domain.HelpSection{Title: fmt.Sprint("S", i), Rows: make([]domain.HelpRow, n)})
	}
	return out
}

func TestHelpPackSplitsLongSections(t *testing.T) {
	// Lines of 10, a gap of 5, columns 100 high: 10 lines a column.
	cols := helpPack(helpRowsOf(3, 25), 100, 10, 5)
	require.Len(t, cols, 4)
	var rows []int
	for _, col := range cols {
		require.LessOrEqual(t, col.h, 100)
		for _, seg := range col.segs {
			rows = append(rows, len(seg.rows))
		}
	}
	// S0 (title + 3 = 40) and S1 (gap, title + 4 = 55); then S1 goes on
	// under its repeated title, 9 rows a column: 9, 9 and the last 3.
	require.Equal(t, []int{3, 4, 9, 9, 3}, rows)
	require.False(t, cols[0].segs[1].cont)
	require.True(t, cols[1].segs[0].cont)
	require.Equal(t, 3+4, cols[1].segs[0].from)
	// A title never ends a column alone.
	cols = helpPack(helpRowsOf(8, 3), 100, 10, 5)
	require.Len(t, cols[0].segs, 1)
	require.Nil(t, helpPack(helpRowsOf(1), 15, 10, 5), "no room for a title and a row")
}

// Every row is drawn or counted in "+N more", and the sheet fits the output,
// from a small laptop to 4K, with more and more custom binds.
func TestHelpFitsEveryOutput(t *testing.T) {
	defaults := []int{3, 4, 4, 6, 6, 2, 2, 3} // the default sections
	for _, out := range []struct {
		name          string
		w, h, mmw, mh int
		scale         float64
		fitsAll       int // custom rows that must all show
	}{
		{"720p 13in", 1280, 720, 290, 165, 1, 100},
		{"1080p 24in", 1920, 1080, 530, 300, 1, 200},
		{"1440p 27in", 2560, 1440, 600, 340, 1, 200},
		{"4K 27in x2", 3840, 2160, 600, 340, 2, 200},
		{"4K 27in x1", 3840, 2160, 600, 340, 1, 200},
	} {
		for _, custom := range []int{0, 14, 50, 100, 200, 1000} {
			c := &domain.HelpContent{Title: "Shortcuts", Note: "⌘ = Super", Footer: "⌘⇧ ? or Esc to close"}
			total := 0
			for i, n := range append(append([]int{}, defaults...), custom) {
				s := domain.HelpSection{Title: fmt.Sprint("SECTION ", i)}
				for r := range n {
					s.Rows = append(s.Rows, domain.HelpRow{Keys: fmt.Sprintf("⌘⌃ %d", r), Action: "gtkls-bitwarden-client"})
				}
				total += n
				c.Sections = append(c.Sections, s)
			}
			m := int(24 * out.scale)
			maxW, maxH := out.w-2*m, out.h-2*m
			bg, fg := Colors("", "#1c1c1c", "")
			var h Help
			pix, w, ht := h.Draw(c, maxW, maxH, Style{FontPx: FontPixels(out.w, out.h, out.mmw, out.mh, out.scale, 0), Background: bg, Foreground: fg})
			name := fmt.Sprintf("%s, %d custom", out.name, custom)
			require.NotNil(t, pix, name)
			require.LessOrEqual(t, w, maxW, name)
			require.LessOrEqual(t, ht, maxH, name)
			require.GreaterOrEqual(t, h.hidden, 0, name)
			require.LessOrEqual(t, h.hidden, total, name)
			if custom <= out.fitsAll {
				require.Zero(t, h.hidden, name)
			} else {
				require.Positive(t, h.hidden, name)
			}
		}
	}
}

// Balanced columns can pair two wide rows in one column: the tallest
// columns, narrower, keep the full font.
func TestHelpKeepsTallestColumnsWhenNarrower(t *testing.T) {
	const narrow, wide = "a", "⌘⌃⌥⇧ wwwwwwwwwwwwwwww"
	c := &domain.HelpContent{Sections: []domain.HelpSection{{Title: "S", Rows: []domain.HelpRow{
		{Keys: narrow, Action: "x"}, {Keys: narrow, Action: "x"}, {Keys: wide, Action: "x"},
		{Keys: wide, Action: "x"}, {Keys: narrow, Action: "x"},
	}}}}
	var h Help
	require.True(t, h.setFace(helpStyle().FontPx))
	mt := h.metrics()
	// Room for a title and 4 rows: 4 + 1 rows ("S (cont.)" over the last).
	maxH := 2*mt.pad + mt.headH + mt.footH + 5*h.lineH
	act := h.measure("x")
	maxW := 2*mt.pad + h.measure(wide) + mt.gap + act + mt.colGap + max(h.measure("S"+helpCont), h.measure(narrow)) + mt.gap + act
	pix, w, ht := h.Draw(c, maxW, maxH, helpStyle())
	require.NotNil(t, pix)
	require.Zero(t, h.hidden)
	require.Equal(t, maxW, w, "tallest columns at full size")
	require.Equal(t, maxH, ht)
}

// The footer keeps "+N more" when the toggle chord does not fit beside it,
// and a sheet with no room for a row draws nothing.
func TestHelpFooterKeepsCount(t *testing.T) {
	var h Help
	c := helpContent(1, 40)
	c.Title, c.Note, c.Sections[0].Title = "S", "", "S"
	require.True(t, h.setFace(helpStyle().FontPx*helpScales[len(helpScales)-1]))
	mt := h.metrics()
	// The chord alone is wider than the sheet may be: the count replaces it.
	maxW := max(h.measure("+40 more"), h.measure("⌘⌃⌥⇧ 39")+mt.gap+h.measure("action")) + 2*mt.pad + 2
	c.Footer = strings.Repeat("x", 80)
	pix, w, ht := h.Draw(c, maxW, 200, helpStyle())
	require.NotNil(t, pix)
	require.Positive(t, h.hidden)
	require.LessOrEqual(t, w, maxW)
	require.LessOrEqual(t, ht, 200)
	pix, _, _ = h.Draw(c, 4096, 40, helpStyle())
	require.Nil(t, pix)
	require.Zero(t, h.hidden)
}

// A sheet whose rows all fit but not its long footer keeps every row at
// full size, under the Escape hint.
func TestHelpFooterFallsBackToEscape(t *testing.T) {
	var h Help
	c := &domain.HelpContent{Title: "S", Footer: strings.Repeat("x", 80), Sections: []domain.HelpSection{{Title: "S", Rows: []domain.HelpRow{{Keys: "a", Action: "x"}}}}}
	require.True(t, h.setFace(helpStyle().FontPx))
	mt := h.metrics()
	maxW := h.measure(helpEscHint) + 2*mt.pad
	full := 2*mt.pad + mt.headH + mt.footH + 2*h.lineH
	pix, w, ht := h.Draw(c, maxW, 4096, helpStyle())
	require.NotNil(t, pix)
	require.Zero(t, h.hidden)
	require.Equal(t, maxW, w, "as wide as the Escape hint")
	require.Equal(t, full, ht, "full-size font")
}

// When rows must be left out, the narrow rows before a wide one stay.
func TestHelpOverflowKeepsRowPrefix(t *testing.T) {
	var h Help
	c := &domain.HelpContent{Title: "S", Sections: []domain.HelpSection{{Title: "S", Rows: []domain.HelpRow{
		{Keys: "a", Action: "x"}, {Keys: "b", Action: "x"}, {Keys: "⌘⌃⌥⇧ " + strings.Repeat("w", 26), Action: "x"}, {Keys: "c", Action: "x"},
	}}}}
	require.True(t, h.setFace(helpStyle().FontPx*helpScales[len(helpScales)-1]))
	mt := h.metrics()
	maxW := max(h.measure("+2 more"), h.measure("S")+mt.gap+h.measure("x")) + 2*mt.pad + 4
	pix, w, _ := h.Draw(c, maxW, 4096, helpStyle())
	require.NotNil(t, pix)
	require.LessOrEqual(t, w, maxW)
	require.Equal(t, 2, h.hidden, "a and b shown, the wide row and the rest counted")
}

func TestHelpClip(t *testing.T) {
	var h Help
	if got := h.clip("abcdef", 4); got != "abc…" {
		t.Fatalf("clip: %q", got)
	}
	if got := h.clip("abcd", 4); got != "abcd" {
		t.Fatalf("exact: %q", got)
	}
	if got := h.clip("⌘⌘⌘⌘⌘", 3); got != "⌘⌘…" {
		t.Fatalf("runes: %q", got)
	}
}
