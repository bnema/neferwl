package control

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
	"github.com/bnema/neferwl/internal/ports"
)

func TestShotDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captures := make(chan domain.CaptureRequest)
		captured := make(chan domain.CaptureDone)
		shooter := NewShooter(captures, captured, t.TempDir())
		defer shooter.close()
		s := &Server{ids: workspaceid.WithPrefix("test"), shooter: shooter, injector: newInjector(injectKeymap(t), nil), done: make(chan struct{})}
		defer s.injector.km.Close()
		out := make(chan ports.ControlRequest)
		for _, tc := range []struct {
			wire                  string
			op                    string
			output                string
			inline, fail, timeout bool
		}{
			{`{"op":"shot","outputs":["A"],"inline":true}`, "shot", "A", true, false, false},
			{`{"op":"shot"}`, "shot", "", false, false, false},
			{`{"op":"do","action":"none","shot":true}`, "do", "", false, false, false},
			{`{"op":"inject","kind":"key","combo":"a","shot":["A"]}`, "inject", "A", false, false, false},
			{`{"op":"shot","outputs":["A"]}`, "shot", "A", false, true, false},
			{`{"op":"shot","outputs":["A"]}`, "shot", "A", false, false, true},
		} {
			var req request
			if err := json.Unmarshal([]byte(tc.wire), &req); err != nil {
				t.Fatal(err)
			}
			coreDone := make(chan struct{})
			go func() {
				defer close(coreDone)
				message := <-out
				var shots []domain.ShotRequest
				var wait domain.WaitLevel
				var caps domain.Caps
				var response chan<- ports.ControlReply
				switch r := message.(type) {
				case ports.ControlDo:
					shots, wait, caps, response = r.Shots, r.Wait, r.Caps, r.Reply
					if r.Action != "none" {
						t.Errorf("action %q", r.Action)
					}
				case ports.ControlInject:
					r.Admission <- ports.ControlAdmission{}
					shots, wait, caps, response = r.Shots, r.Wait, r.Caps, r.Reply
				default:
					t.Errorf("message %T", message)
					return
				}
				if len(shots) != 1 || shots[0].Output != tc.output || wait != domain.WaitPresented || caps != domain.CapsAll {
					t.Errorf("forwarded %+v %v %v", shots, wait, caps)
				}
				timedOut := ""
				if tc.timeout {
					timedOut = ports.ControlErrTimeout
				}
				response <- ports.ControlReply{Done: domain.WaitPresented, Shots: []domain.ShotRequest{{Output: "A", MinSeq: 9, Width: 1, Height: 1}}, Err: timedOut}
				q := <-captures
				if q.MinSeq != 9 || q.Output != "A" {
					t.Errorf("capture: %+v", q)
				}
				copy(q.Mapped, []byte{0, 0, 255, 255})
				var err error
				if tc.fail {
					err = errors.New("capture refused")
				}
				captured <- domain.CaptureDone{ID: q.ID, Err: err}
			}()
			announced := false
			got := s.dispatch(context.Background(), req, domain.CapsAll, out, &announced)
			<-coreDone
			if tc.fail {
				if got.OK || got.Error != ports.ControlErrCaptureFailed {
					t.Fatal(got)
				}
				continue
			}
			if tc.timeout {
				if got.OK || got.Error != "timeout" {
					t.Fatal(got)
				}
			} else if !got.OK {
				t.Fatal(got)
			}
			if len(got.Shots) != 1 || got.Shots[0].Seq != 9 || (len(got.Shots[0].PNG) > 0) != tc.inline {
				t.Fatal(got)
			}
		}
	})
}

func TestShotDispatchValidation(t *testing.T) {
	s := &Server{}
	announced := false
	for _, wire := range []string{`{"op":"shot"}`, `{"op":"do","action":"quit","shot":true}`, `{"op":"inject","kind":"key","combo":"a","shot":["A"]}`, `{"op":"shot","raw":true}`, `{"op":"do","shot":"A"}`} {
		var req request
		if err := json.Unmarshal([]byte(wire), &req); err != nil {
			t.Fatal(err)
		}
		got := s.dispatch(context.Background(), req, domain.CapsAll, nil, &announced)
		if got.OK || got.Error != ports.ControlErrBadRequest || got.Detail == "" {
			t.Fatal(got)
		}
		if req.Raw && got.Detail != "raw shots need --every-frame" {
			t.Fatal(got)
		}
	}
}

func TestShotDispatchCaptureErrors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		coreErr       string
		captureErr    error
		cancelRequest bool
		want          string
	}{
		{name: "deadline waiting for shooter", want: ports.ControlErrTimeout},
		{name: "core timeout and deadline", coreErr: ports.ControlErrTimeout, want: ports.ControlErrTimeout},
		{name: "capture failure", captureErr: errors.New("capture refused"), want: ports.ControlErrCaptureFailed},
		{name: "core timeout and capture failure", coreErr: ports.ControlErrTimeout, captureErr: errors.New("capture refused"), want: ports.ControlErrTimeout},
		{name: "request canceled", cancelRequest: true, want: ports.ControlErrTimeout},
		{name: "unrelated capture cancellation", captureErr: context.Canceled, want: ports.ControlErrCaptureFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				captures := make(chan domain.CaptureRequest)
				captured := make(chan domain.CaptureDone)
				s := &Server{ids: workspaceid.WithPrefix("test"), shooter: NewShooter(captures, captured, t.TempDir())}
				defer s.shooter.close()
				out := make(chan ports.ControlRequest)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() {
					r := (<-out).(ports.ControlDo)
					r.Reply <- ports.ControlReply{Done: domain.WaitPresented, Err: tc.coreErr, Shots: []domain.ShotRequest{
						{Output: "A", MinSeq: 9, Width: 1, Height: 1},
						{Output: "B", MinSeq: 10, Width: 1, Height: 1},
					}}
					q := <-captures
					captured <- domain.CaptureDone{ID: q.ID}
					if tc.captureErr != nil {
						q = <-captures
						captured <- domain.CaptureDone{ID: q.ID, Err: tc.captureErr}
					}
				}()
				if tc.cancelRequest {
					go func() {
						synctest.Wait()
						cancel()
					}()
				}
				timeout := "1s"
				announced := false
				got := s.dispatch(ctx, request{Op: "shot", Timeout: &timeout, Inline: true}, domain.CapsAll, out, &announced)
				if got.OK || got.Error != tc.want || got.Detail == "" {
					t.Fatalf("reply: %+v, want error %q", got, tc.want)
				}
				if len(got.Shots) != 1 || got.Shots[0].Output != "A" || got.Shots[0].Seq != 9 || len(got.Shots[0].PNG) == 0 {
					t.Fatalf("partial shots lost: %+v", got.Shots)
				}
			})
		})
	}
}

// A lock that lands after core replied and while the pixels are copied drops
// the capture: the client gets locked, and no file stays behind.
func TestShotDispatchLockedAfterCoreReply(t *testing.T) {
	for _, lockAt := range []string{"before read", "after first file"} {
		t.Run(lockAt, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var protected atomic.Bool
				gate := portsmocks.NewMockSessionSecurity(t)
				gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState {
					return domain.SecurityState{Generation: 1, Protected: protected.Load()}
				})
				captures := make(chan domain.CaptureRequest)
				captured := make(chan domain.CaptureDone)
				dir := t.TempDir()
				shooter := NewShooter(captures, captured, dir)
				shooter.security = gate
				defer shooter.close()
				s := &Server{ids: workspaceid.WithPrefix("test"), shooter: shooter, done: make(chan struct{})}
				out := make(chan ports.ControlRequest)
				shots := []domain.ShotRequest{{Output: "A", MinSeq: 9, Width: 1, Height: 1}}
				if lockAt == "after first file" {
					shots = append(shots, domain.ShotRequest{Output: "B", MinSeq: 9, Width: 1, Height: 1})
				}
				go func() {
					r := (<-out).(ports.ControlDo)
					r.Reply <- ports.ControlReply{Done: domain.WaitPresented, Shots: shots}
					for i := range shots {
						q := <-captures
						if lockAt == "before read" || i == 1 {
							// "after first file": the first file is on disk, the
							// shooter waits for the second capture.
							protected.Store(true)
						}
						captured <- domain.CaptureDone{ID: q.ID}
						synctest.Wait()
						if protected.Load() {
							return
						}
					}
				}()
				announced := false
				got := s.dispatch(context.Background(), request{Op: "shot", Inline: true}, domain.CapsAll, out, &announced)
				if got.OK || got.Error != ports.ControlErrLocked || len(got.Shots) != 0 || got.Detail != "" {
					t.Fatalf("reply = %+v", got)
				}
				files, err := os.ReadDir(dir)
				if err != nil || len(files) != 0 {
					t.Fatalf("files left: %v %v", files, err)
				}
			})
		})
	}
}

func TestShotDispatchNotLockedKeepsFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := portsmocks.NewMockSessionSecurity(t)
		gate.EXPECT().Snapshot().Return(domain.SecurityState{Generation: 1})
		captures := make(chan domain.CaptureRequest)
		captured := make(chan domain.CaptureDone)
		dir := t.TempDir()
		shooter := NewShooter(captures, captured, dir)
		shooter.security = gate
		defer shooter.close()
		s := &Server{ids: workspaceid.WithPrefix("test"), shooter: shooter, done: make(chan struct{})}
		out := make(chan ports.ControlRequest)
		go func() {
			r := (<-out).(ports.ControlDo)
			r.Reply <- ports.ControlReply{Done: domain.WaitPresented, Shots: []domain.ShotRequest{{Output: "A", MinSeq: 9, Width: 1, Height: 1}}}
			q := <-captures
			captured <- domain.CaptureDone{ID: q.ID}
		}()
		announced := false
		got := s.dispatch(context.Background(), request{Op: "shot"}, domain.CapsAll, out, &announced)
		if !got.OK || len(got.Shots) != 1 {
			t.Fatalf("reply = %+v", got)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
			t.Fatalf("files: %v %v", files, err)
		}
	})
}
