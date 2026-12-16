package core

import (
	"context"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"testing"
	"testing/synctest"
	"time"
)

func TestControlOutputCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cfg domain.Config
		cfg.Keyboard.CmdKey = "super"
		cfg.Layout.MaxColumns = 2
		c := newSizedCore(t, cfg)
		control := make(chan ports.ControlRequest)
		runtime := make(chan ports.OutputRuntimeRequest, 1)
		output := make(chan ports.OutputEvent)
		c.ch.Control, c.ch.RuntimeOutputs, c.ch.Output = control, runtime, output
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		defer func() { cancel(); discardedErr := <-done; _ = discardedErr }()
		reply := make(chan ports.ControlReply, 1)
		control <- ports.ControlOutput{Caps: domain.CapRead, Reply: reply}
		synctest.Wait()
		if r := <-reply; r.Err != ports.ControlErrForbidden {
			t.Fatal(r)
		}
		control <- ports.ControlOutput{Caps: domain.CapAdmin, Reply: reply}
		synctest.Wait()
		req := <-runtime
		req.Reply <- ports.OutputRuntimeResult{Name: "HEADLESS-1"}
		req.Wake <- struct{}{}
		synctest.Wait()
		if len(reply) != 0 {
			t.Fatal("replied before announcement")
		}
		output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "HEADLESS-1", Width: 100, Height: 80, Virtual: true}}
		synctest.Wait()
		if r := <-reply; len(r.State.Outputs) != 1 {
			t.Fatal(r)
		}
		control <- ports.ControlOutput{Name: "HEADLESS-1", Remove: true, Caps: domain.CapAdmin, Reply: reply}
		synctest.Wait()
		req = <-runtime
		output <- ports.OutputRemoved{Name: "HEADLESS-1"}
		req.Reply <- ports.OutputRuntimeResult{Name: "HEADLESS-1"}
		req.Wake <- struct{}{}
		synctest.Wait()
		if r := <-reply; len(r.State.Outputs) != 0 {
			t.Fatal(r)
		}
	})
}

// A removal whose name a file declaration takes over completes once core
// processed the replacement's announcement, so the reply shows it.
func TestControlOutputRemoveReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cfg domain.Config
		cfg.Keyboard.CmdKey = "super"
		cfg.Layout.MaxColumns = 2
		c := newSizedCore(t, cfg)
		control := make(chan ports.ControlRequest)
		runtime := make(chan ports.OutputRuntimeRequest, 1)
		output := make(chan ports.OutputEvent)
		c.ch.Control, c.ch.RuntimeOutputs, c.ch.Output = control, runtime, output
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		defer func() { cancel(); discardedErr := <-done; _ = discardedErr }()
		output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "X", Width: 100, Height: 80, Virtual: true}}
		synctest.Wait()
		reply := make(chan ports.ControlReply, 1)
		control <- ports.ControlOutput{Name: "X", Remove: true, Caps: domain.CapAdmin, Reply: reply}
		synctest.Wait()
		req := <-runtime
		req.Reply <- ports.OutputRuntimeResult{Name: "X", Replaced: true}
		req.Wake <- struct{}{}
		synctest.Wait()
		output <- ports.OutputRemoved{Name: "X"}
		synctest.Wait()
		if len(reply) != 0 {
			t.Fatal("replied before the replacement was announced")
		}
		output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "X", Width: 200, Height: 80, Virtual: true}}
		synctest.Wait()
		r := <-reply
		if r.Err != "" || len(r.State.Outputs) != 1 || r.State.Outputs[0].Name != "X" {
			t.Fatal(r)
		}
		// An announcement that follows the request counts even when core
		// processes it before the backend's answer.
		control <- ports.ControlOutput{Name: "X", Remove: true, Caps: domain.CapAdmin, Reply: reply}
		synctest.Wait()
		req = <-runtime
		output <- ports.OutputRemoved{Name: "X"}
		output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "X", Width: 300, Height: 80, Virtual: true}}
		req.Reply <- ports.OutputRuntimeResult{Name: "X", Replaced: true}
		req.Wake <- struct{}{}
		synctest.Wait()
		if r := <-reply; r.Err != "" || len(r.State.Outputs) != 1 {
			t.Fatal(r)
		}
		// A stale queued add of the old lifetime, without a removal before
		// it, does not end the wait; without a replacement it times out.
		control <- ports.ControlOutput{Name: "X", Remove: true, Caps: domain.CapAdmin, Reply: reply}
		synctest.Wait()
		req = <-runtime
		output <- ports.OutputAdded{Info: domain.OutputInfo{Name: "X", Width: 300, Height: 80, Virtual: true}}
		req.Reply <- ports.OutputRuntimeResult{Name: "X", Replaced: true}
		req.Wake <- struct{}{}
		synctest.Wait()
		if len(reply) != 0 {
			t.Fatal("stale add ended the wait")
		}
		time.Sleep(runtimeOutputTimeout)
		synctest.Wait()
		if r := <-reply; r.Err != ports.ControlErrTimeout {
			t.Fatal(r)
		}
	})
}

// A DRM desktop has no runtime outputs: the channel is nil and the request
// is refused at once, with no wait and no state in the reply.
func TestControlOutputNilChannel(t *testing.T) {
	var cfg domain.Config
	cfg.Keyboard.CmdKey = "super"
	cfg.Layout.MaxColumns = 2
	c := newSizedCore(t, cfg)
	c.addScreen(domain.OutputInfo{Name: "A", Width: 100, Height: 80})
	reply := make(chan ports.ControlReply, 1)
	if err := c.control(context.Background(), ports.ControlOutput{Name: "X", Caps: domain.CapAdmin, Reply: reply}); err != nil {
		t.Fatal(err)
	}
	r := <-reply
	if r.Err != ports.ControlErrBadRequest || len(r.State.Outputs) != 0 || len(c.outputWaits) != 0 {
		t.Fatalf("reply = %+v waits = %d", r, len(c.outputWaits))
	}
}
