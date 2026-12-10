package overlaydraw

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/bnema/neferwl/internal/domain"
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
	if w <= 0 || ht <= 0 || len(pix) != w*ht*4 || pix[3] != 0 {
		t.Fatalf("buffer %dx%d, len %d, corner alpha %d", w, ht, len(pix), pix[3])
	}
	if mid := (ht/2*w + w/2) * 4; pix[mid+3] == 0 {
		t.Fatal("transparent middle")
	}
	saved := bytes.Clone(pix)
	again, ww, hh := h.Draw(c, 4096, 4096, helpStyle())
	if ww != w || hh != ht || !bytes.Equal(saved, again) || &pix[0] != &again[0] {
		t.Fatal("redraw changed pixels, size or storage")
	}
	// Symbols are drawn as shapes: a row of them is not blank.
	var blank Help
	plain := &domain.HelpContent{Sections: []domain.HelpSection{{Title: "S", Rows: []domain.HelpRow{{Keys: "    ", Action: "a"}}}}}
	sym := &domain.HelpContent{Sections: []domain.HelpSection{{Title: "S", Rows: []domain.HelpRow{{Keys: "⌘⌃⌥⇧", Action: "a"}}}}}
	a, _, _ := blank.Draw(plain, 4096, 4096, helpStyle())
	a = bytes.Clone(a)
	b, _, _ := blank.Draw(sym, 4096, 4096, helpStyle())
	if bytes.Equal(a, b) {
		t.Fatal("modifier symbols drew nothing")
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

func TestHelpColumnsBalanced(t *testing.T) {
	var sections []domain.HelpSection
	for _, rows := range []int{3, 4, 4, 6, 6, 2, 2, 2} {
		sections = append(sections, domain.HelpSection{Rows: make([]domain.HelpRow, rows)})
	}
	cols := helpColumns(sections, 2, 10, 5)
	if len(cols) != 2 {
		t.Fatalf("%d columns", len(cols))
	}
	// In order, the best split is 3+4+4+6 rows | 6+2+2+2 rows.
	if len(cols[0].sections) != 4 || max(cols[0].h, cols[1].h) != 4*10+5*10+5*10+7*10+3*5 {
		t.Fatalf("not the shortest split: %d sections, %d and %d", len(cols[0].sections), cols[0].h, cols[1].h)
	}
	if one := helpColumns(sections, 1, 10, 5); len(one) != 1 || len(one[0].sections) != len(sections) {
		t.Fatal("one column split")
	}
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
