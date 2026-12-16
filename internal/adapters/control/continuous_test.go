package control

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

// Every-frame capture goes to core as a ControlCapture: the adapter only
// supplies a start's default directory and relays core's (or the backend's) reply.
func TestContinuousDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Server{framesDir: "/session/shots/frames"}
		out := make(chan ports.ControlRequest)
		for _, tc := range []struct {
			stop            bool
			code            string
			req, dir, reply string
		}{
			{false, "", "", s.framesDir, s.framesDir},
			{false, "", "/rec", "/rec", "/rec"},
			{true, "", "", "", "/elsewhere/rec"},
			{true, "", "/ignored", "", "/elsewhere/rec"},
			{false, ports.ControlErrLocked, "", s.framesDir, s.framesDir},
		} {
			go func() {
				r := (<-out).(ports.ControlCapture)
				if r.Dir != tc.dir || r.Stop != tc.stop || r.Caps != domain.CapsAll || cap(r.Reply) != 1 {
					t.Error(r)
				}
				r.Reply <- ports.ContinuousCaptureResult{Dir: tc.reply, Err: tc.code}
			}()
			announced := false
			got := s.dispatch(context.Background(), request{Op: "shot", EveryFrame: !tc.stop, Stop: tc.stop, Dir: tc.req}, domain.CapsAll, out, &announced)
			if got.OK != (tc.code == "") || got.Error != tc.code || got.Dir != tc.reply {
				t.Fatal(got)
			}
		}
	})
}
