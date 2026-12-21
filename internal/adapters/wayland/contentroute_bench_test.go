package wayland

import (
	"testing"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// BenchmarkGameContentRouting measures a stream delivered to one output
// while a second output keeps its own unchanged content.
func BenchmarkGameContentRouting(b *testing.B) {
	s := &Server{}
	r := newContentRouter(s, s.release, s.bufferReferenced, nil)
	primary, primaryReturn := r.attach("primary")
	secondary, secondaryReturn := r.attach("secondary")
	game, static := solid(1), solid(2)
	game.ContentType = domain.ContentGame
	full := damage{full: true}
	firstGame, firstStatic := r.publish(game, full), r.publish(static, full)
	r.setRoutes([]domain.ContentRoute{
		{Output: "primary", Gen: 1, Windows: []domain.WindowID{game.ID}},
		{Output: "secondary", Gen: 1, Windows: []domain.WindowID{static.ID}},
	})
	consumeRoutedFrame(b, primary, primaryReturn, firstGame)
	consumeRoutedFrame(b, secondary, secondaryReturn, firstStatic)

	b.ReportAllocs()
	for b.Loop() {
		frame := r.publish(game, full)
		consumeRoutedFrame(b, primary, primaryReturn, frame)
	}
	// Nothing drains the secondary in the timed loop, so an unexpected
	// delivery remains observable even if later frames are coalesced.
	select {
	case batch := <-secondary:
		b.Fatalf("static secondary received a batch during the game stream: %d items", len(batch.Items))
	default:
	}
}

func consumeRoutedFrame(b *testing.B, in <-chan *domain.ContentBatch, ret ports.ContentReturn, want domain.SurfaceContent) {
	select {
	case batch := <-in:
		if batch.Routes != 1 || len(batch.Items) != 1 {
			b.Fatalf("expected one item at route generation 1, got %d items at generation %d", len(batch.Items), batch.Routes)
		}
		got := batch.Items[0]
		if got.ID != want.ID || got.Seq != want.Seq || got.ContentType != want.ContentType || got.Empty() {
			b.Fatalf("unexpected routed frame: ID=%d Seq=%d ContentType=%d", got.ID, got.Seq, got.ContentType)
		}
		batch.Reset()
		ret.Return(batch)
	default:
		b.Fatalf("no delivery for window %d, sequence %d", want.ID, want.Seq)
	}
}

func TestContentRouterForgetBoundsSeqMap(t *testing.T) {
	s := &Server{}
	r := newContentRouter(s, s.release, s.bufferReferenced, nil)
	for id := domain.WindowID(1); id <= 64; id++ {
		r.publish(solid(id), damage{full: true})
		r.publish(domain.SurfaceContent{ID: id}, damage{full: true})
		r.forget(id)
	}
	if len(r.contentSeq) != 0 {
		t.Fatalf("contentSeq retained %d entries after forget, want 0", len(r.contentSeq))
	}
}
