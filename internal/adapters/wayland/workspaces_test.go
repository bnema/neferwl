package wayland

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bnema/neferwl/internal/domain"

	"bnema.dev/wlturbo"
	ext "github.com/bnema/go-wayland-bindings/server/extworkspace"
	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/adapters/workspaceid"
	"github.com/bnema/neferwl/internal/ports"
)

// workspaceEventOrder records dispatch order across manager and child objects.
type workspaceEventOrder struct {
	mu     sync.Mutex
	events []uint32
}

func (o *workspaceEventOrder) add(v uint32) {
	if o != nil {
		o.mu.Lock()
		o.events = append(o.events, v)
		o.mu.Unlock()
	}
}
func (o *workspaceEventOrder) take() []uint32 {
	o.mu.Lock()
	defer o.mu.Unlock()
	v := slices.Clone(o.events)
	o.events = nil
	return v
}

type workspaceEvents struct {
	wlturbo.BaseProxy
	client   *wlturbo.Display
	events   chan [2]uint32
	idEvents chan string
	order    *workspaceEventOrder
}

func (p *workspaceEvents) Dispatch(e *wlturbo.Event) {
	v := [2]uint32{uint32(e.Opcode), 0}
	if e.Opcode == uint16(ext.ExtWorkspaceManagerV1EventWorkspaceGroup) || e.Opcode == uint16(ext.ExtWorkspaceManagerV1EventWorkspace) {
		v[1] = e.Uint32()
		child := &workspaceChildEvents{events: p.events, idEvents: p.idEvents, order: p.order, group: e.Opcode == uint16(ext.ExtWorkspaceManagerV1EventWorkspaceGroup)}
		child.SetID(v[1])
		registerWireProxy(p.client, child)
	}
	p.order.add(v[0])
	p.events <- v
}

type workspaceChildEvents struct {
	wlturbo.BaseProxy
	events   chan [2]uint32
	group    bool
	idEvents chan string
	order    *workspaceEventOrder
}

func (p *workspaceChildEvents) Dispatch(e *wlturbo.Event) {
	// Encode the interface in the upper byte to distinguish manager, group and handle.
	kind := uint32(2)
	if p.group {
		kind = 1
	}
	v := [2]uint32{kind<<8 | uint32(e.Opcode), 0}
	switch {
	case p.group && (e.Opcode == uint16(ext.ExtWorkspaceGroupHandleV1EventOutputEnter) || e.Opcode == uint16(ext.ExtWorkspaceGroupHandleV1EventOutputLeave)):
		v[1] = e.Uint32()
	case p.group && (e.Opcode == uint16(ext.ExtWorkspaceGroupHandleV1EventWorkspaceEnter) || e.Opcode == uint16(ext.ExtWorkspaceGroupHandleV1EventWorkspaceLeave)):
		v[1] = e.Uint32()
	case !p.group && (e.Opcode == uint16(ext.ExtWorkspaceHandleV1EventState) || e.Opcode == uint16(ext.ExtWorkspaceHandleV1EventCapabilities)):
		v[1] = e.Uint32()
	case !p.group && e.Opcode == uint16(ext.ExtWorkspaceHandleV1EventId):
		p.idEvents <- e.String()
	}
	p.order.add(v[0])
	p.events <- v
}

// awaitWorkspaceBatch dispatches c until the manager's next done event and
// returns every event received up to it, done included. Each snapshot the
// forwarder applies ends in one done, so this joins its application. A
// roundtrip then checks that nothing trails it, a second done included, so
// each batch belongs to the snapshot that produced it.
func awaitWorkspaceBatch(t *testing.T, c *wlturbo.Display, p *workspaceEvents) [][2]uint32 {
	t.Helper()
	var batch [][2]uint32
	done := false
	dispatchWire(t, c, "workspace done", func() bool {
		for !done && len(p.events) > 0 {
			v := <-p.events
			batch = append(batch, v)
			done = v[0] == ext.ExtWorkspaceManagerV1EventDone
		}
		return done
	})
	roundtripWithin(t, c, 2*time.Second)
	if len(p.events) > 0 {
		t.Fatalf("events after the snapshot's done: %v", <-p.events)
	}
	return batch
}

//testpolicy:realtime real Wayland unix socket between the display loop and a wlturbo client; kernel readiness is not a durably blocked bubble operation
func TestWorkspaceProtocol(t *testing.T) {
	dir := t.TempDir()
	events := make(chan ports.ClientEvent, 16)
	snapshots := make(chan domain.Workspaces, 1)
	s, err := New(Options{RuntimeDir: dir, Outputs: testOutputs, WorkspaceIDs: workspaceid.WithPrefix("0a1b2c3d"), Permissions: allowAllForTest(t, domain.CapWindows)}, Channels{Events: events, Workspaces: snapshots}, logging.For(context.Background(), "wayland"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	run := guardedServerRun(t, s, ctx)
	go func() { done <- run() }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	c := protocolClient(t, s, dir)
	// Seed the state on the display goroutine: an empty Do after a channel
	// send does not join the forwarder goroutine that receives it.
	initial := domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "1", Active: true}, {ID: 43, Name: "2", Index: 1}}}}}
	if !s.display.Do(func() { s.updateWorkspaces(initial) }) {
		t.Fatal("display stopped")
	}
	managerID := bindProtocol(t, c, "ext_workspace_manager_v1")
	p := &workspaceEvents{client: c, events: make(chan [2]uint32, 128), idEvents: make(chan string, 16)}
	p.SetID(managerID)
	registerWireProxy(c, p)
	var handle, secondHandle uint32
	for _, v := range awaitWorkspaceBatch(t, c, p) {
		if v[0] == ext.ExtWorkspaceManagerV1EventWorkspace {
			if handle == 0 {
				handle = v[1]
			} else {
				secondHandle = v[1]
			}
		}
	}
	if handle == 0 || secondHandle == 0 {
		t.Fatal("workspace not announced")
	}
	// A dynamic workspace sends "<launch prefix>-<core ID>".
	select {
	case id := <-p.idEvents:
		if id != "0a1b2c3d-42" {
			t.Fatalf("workspace id %q, want 0a1b2c3d-42", id)
		}
	default:
		t.Fatal("workspace sent no id")
	}
	out := bindProtocol(t, c, "wl_output")
	registerProtocol(t, c, out)
	entered := false
	doneCount := 0
	for i := 0; i < 8 && !entered; i++ {
		if err := c.Roundtrip(); err != nil {
			t.Fatal(err)
		}
		for len(p.events) > 0 {
			v := <-p.events
			if v == [2]uint32{1<<8 | ext.ExtWorkspaceGroupHandleV1EventOutputEnter, out} {
				entered = true
			}
			if v[0] == ext.ExtWorkspaceManagerV1EventDone {
				doneCount++
			}
		}
	}
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	for len(p.events) > 0 {
		if (<-p.events)[0] == ext.ExtWorkspaceManagerV1EventDone {
			doneCount++
		}
	}
	if !entered || doneCount != 1 {
		t.Fatalf("late output enter=%v, done=%d", entered, doneCount)
	}
	if len(p.idEvents) != 1 { // the second workspace's; the first was read above
		t.Fatalf("id events left = %d, want 1", len(p.idEvents))
	}
	requestProtocol(t, c, handle, ext.ExtWorkspaceHandleV1RequestActivate)
	requestProtocol(t, c, secondHandle, ext.ExtWorkspaceHandleV1RequestActivate)
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-events:
		t.Fatalf("activation before commit: %v", v)
	default:
	}
	requestProtocol(t, c, managerID, ext.ExtWorkspaceManagerV1RequestCommit)
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-events:
		if got, ok := v.(ports.WorkspaceActivate); !ok || !slices.Equal(got.IDs, []uint64{42, 43}) {
			t.Fatal(v)
		}
	case <-waylandDeadline(time.Second):
		t.Fatal("no activation")
	}
	select {
	case v := <-events:
		t.Fatalf("extra activation message: %v", v)
	default:
	}
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "1", Hidden: true}, {ID: 43, Name: "2", Index: 1}}}}}
	dispatchUntil(t, c, func() bool {
		for len(p.events) > 0 {
			if v := <-p.events; v == [2]uint32{2<<8 | ext.ExtWorkspaceHandleV1EventState, uint32(ext.ExtWorkspaceHandleV1StateHidden)} {
				return true
			}
		}
		return false
	})
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{}}
	dispatchUntil(t, c, func() bool {
		for len(p.events) > 0 {
			if v := <-p.events; v[0] == 1<<8|ext.ExtWorkspaceGroupHandleV1EventRemoved {
				return true
			}
		}
		return false
	})
}

func TestWorkspaceConfiguredIDAndBatchDone(t *testing.T) {
	dir := t.TempDir()
	snapshots := make(chan domain.Workspaces, 1)
	s, err := New(Options{RuntimeDir: dir, Outputs: testOutputs, WorkspaceIDs: workspaceid.WithPrefix("0a1b2c3d"), Permissions: allowAllForTest(t, domain.CapWindows)}, Channels{Workspaces: snapshots}, logging.For(context.Background(), "wayland"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	run := guardedServerRun(t, s, ctx)
	go func() { done <- run() }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	c := protocolClient(t, s, dir)
	// Bind manager first; the initial two-output batch has exactly one done.
	managerID := bindProtocol(t, c, "ext_workspace_manager_v1")
	p := &workspaceEvents{client: c, events: make(chan [2]uint32, 128), idEvents: make(chan string, 16), order: &workspaceEventOrder{}}
	p.SetID(managerID)
	registerWireProxy(c, p)
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	for len(p.events) > 0 {
		<-p.events
	}
	p.order.take()
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{
		{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "1", Active: true}, {ID: 43, Name: "dev", Configured: "dev", Index: 1, Hidden: true}}},
		{Name: "HEADLESS-2", Workspaces: []domain.WorkspaceInfo{{ID: 44, Name: "1", Active: true}}},
	}}
	// Join the forwarder's application of the snapshot (one done, nothing after).
	awaitWorkspaceBatch(t, c, p)
	order := p.order.take()
	// The second group begins after the first group's workspaces are fully
	// initialized; workspace_enter follows all initial workspace details.
	wantOrder := []uint32{
		ext.ExtWorkspaceManagerV1EventWorkspaceGroup, 1<<8 | ext.ExtWorkspaceGroupHandleV1EventCapabilities,
		ext.ExtWorkspaceManagerV1EventWorkspace, 2<<8 | ext.ExtWorkspaceHandleV1EventId, 2<<8 | ext.ExtWorkspaceHandleV1EventName, 2<<8 | ext.ExtWorkspaceHandleV1EventCoordinates, 2<<8 | ext.ExtWorkspaceHandleV1EventState, 2<<8 | ext.ExtWorkspaceHandleV1EventCapabilities, 1<<8 | ext.ExtWorkspaceGroupHandleV1EventWorkspaceEnter,
		ext.ExtWorkspaceManagerV1EventWorkspace, 2<<8 | ext.ExtWorkspaceHandleV1EventId, 2<<8 | ext.ExtWorkspaceHandleV1EventName, 2<<8 | ext.ExtWorkspaceHandleV1EventCoordinates, 2<<8 | ext.ExtWorkspaceHandleV1EventState, 2<<8 | ext.ExtWorkspaceHandleV1EventCapabilities, 1<<8 | ext.ExtWorkspaceGroupHandleV1EventWorkspaceEnter,
		ext.ExtWorkspaceManagerV1EventWorkspaceGroup, 1<<8 | ext.ExtWorkspaceGroupHandleV1EventCapabilities,
		ext.ExtWorkspaceManagerV1EventWorkspace, 2<<8 | ext.ExtWorkspaceHandleV1EventId, 2<<8 | ext.ExtWorkspaceHandleV1EventName, 2<<8 | ext.ExtWorkspaceHandleV1EventCoordinates, 2<<8 | ext.ExtWorkspaceHandleV1EventState, 2<<8 | ext.ExtWorkspaceHandleV1EventCapabilities, 1<<8 | ext.ExtWorkspaceGroupHandleV1EventWorkspaceEnter,
		ext.ExtWorkspaceManagerV1EventDone,
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("creation order = %v, want %v", order, wantOrder)
	}
	// A configured workspace sends "name:<name>", the others the launch
	// prefix and their core ID, in creation order.
	for _, want := range []string{"0a1b2c3d-42", "name:dev", "0a1b2c3d-44"} {
		select {
		case id := <-p.idEvents:
			if id != want {
				t.Fatalf("id=%q, want %q", id, want)
			}
		default:
			t.Fatalf("workspace %s has no id", want)
		}
	}
	if len(p.idEvents) != 0 {
		t.Fatal("extra id")
	}
	out := bindProtocol(t, c, "wl_output")
	registerProtocol(t, c, out)
	entered, outputDone := 0, 0
	for i := 0; i < 8 && outputDone == 0; i++ {
		if err := c.Roundtrip(); err != nil {
			t.Fatal(err)
		}
		for len(p.events) > 0 {
			v := <-p.events
			if v == [2]uint32{1<<8 | ext.ExtWorkspaceGroupHandleV1EventOutputEnter, out} {
				entered++
			}
			if v[0] == ext.ExtWorkspaceManagerV1EventDone {
				outputDone++
			}
		}
	}
	if entered != 1 || outputDone != 1 {
		t.Fatalf("late output enter=%d done=%d", entered, outputDone)
	}
	second := bindProtocol(t, c, "wl_output")
	registerProtocol(t, c, second)
	entered, outputDone = 0, 0
	for i := 0; i < 8 && outputDone == 0; i++ {
		if err := c.Roundtrip(); err != nil {
			t.Fatal(err)
		}
		for len(p.events) > 0 {
			v := <-p.events
			if v == [2]uint32{1<<8 | ext.ExtWorkspaceGroupHandleV1EventOutputEnter, second} {
				entered++
			}
			if v[0] == ext.ExtWorkspaceManagerV1EventDone {
				outputDone++
			}
		}
	}
	if entered != 1 || outputDone != 1 {
		t.Fatalf("second output enter=%d done=%d", entered, outputDone)
	}
	// A client may destroy a handle without removing the underlying workspace.
	// A subsequent snapshot must not recreate the destroyed protocol object.
	var group, workspace uint32
	// Inspect server resources on the display owner's goroutine.
	if !s.display.Do(func() {
		m := s.workspaceManagers[0]
		group = m.groups["HEADLESS-1"].res.ID()
		workspace = m.handles[42].res.ID()
	}) {
		t.Fatal("display stopped")
	}
	requestProtocol(t, c, workspace, ext.ExtWorkspaceHandleV1RequestDestroy)
	requestProtocol(t, c, group, ext.ExtWorkspaceGroupHandleV1RequestDestroy)
	if err := c.Roundtrip(); err != nil {
		t.Fatal(err)
	}
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "one", Active: true}, {ID: 43, Name: "dev", Configured: "dev", Index: 1, Hidden: true}}}, {Name: "HEADLESS-2", Workspaces: []domain.WorkspaceInfo{{ID: 44, Name: "1", Active: true}}}}}
	for _, v := range awaitWorkspaceBatch(t, c, p) {
		if v[0] == ext.ExtWorkspaceManagerV1EventWorkspace || v[0] == ext.ExtWorkspaceManagerV1EventWorkspaceGroup {
			t.Fatalf("recreated client-destroyed handle: %v", v)
		}
	}
	// A configured rename is a removed handle and a new one (the id is the
	// configured name), on the still-live second group. The destroyed first
	// group remains a tombstone until it disappears.
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "one", Active: true}, {ID: 43, Name: "dev", Configured: "dev", Index: 1, Hidden: true}}}, {Name: "HEADLESS-2", Workspaces: []domain.WorkspaceInfo{{ID: 44, Name: "code", Configured: "code", Active: true}}}}}
	replaced, removed := 0, 0
	for _, v := range awaitWorkspaceBatch(t, c, p) {
		if v[0] == ext.ExtWorkspaceManagerV1EventWorkspace {
			replaced++
		}
		if v[0] == 2<<8|ext.ExtWorkspaceHandleV1EventRemoved {
			removed++
		}
	}
	if replaced != 1 || removed != 1 {
		t.Fatalf("rename replaced=%d removed=%d", replaced, removed)
	}
	select {
	case id := <-p.idEvents:
		if id != "name:code" {
			t.Fatalf("renamed id=%q", id)
		}
	default:
		t.Fatal("missing renamed id")
	}
	if len(p.idEvents) != 0 {
		t.Fatal("extra id")
	}
	// Removing the group clears its tombstone, allowing a new handle on return.
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{}}
	awaitWorkspaceBatch(t, c, p)
	snapshots <- domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "1", Active: true}}}}}
	recreated := 0
	for _, v := range awaitWorkspaceBatch(t, c, p) {
		if v[0] == ext.ExtWorkspaceManagerV1EventWorkspace || v[0] == ext.ExtWorkspaceManagerV1EventWorkspaceGroup {
			recreated++
		}
	}
	if recreated != 2 {
		t.Fatalf("new group and workspace after disappearance: %d", recreated)
	}
}

func TestWorkspaceRetainedHandleAndCommitPermission(t *testing.T) {
	for _, name := range []string{"stop then revoke", "commit before watcher"} {
		t.Run(name, func(t *testing.T) {
			s, events, _, dir := lifecycleServer(t)
			c := protocolClient(t, s, dir)
			snapshot := domain.Workspaces{Outputs: []domain.WorkspaceOutput{{Name: "HEADLESS-1", Workspaces: []domain.WorkspaceInfo{{ID: 42, Name: "1", Active: true}}}}}
			if !s.display.Do(func() { s.updateWorkspaces(snapshot) }) {
				t.Fatal("display stopped")
			}
			id := bindVersion(t, c, "ext_workspace_manager_v1", 1)
			p := &workspaceEvents{client: c, events: make(chan [2]uint32, 32), idEvents: make(chan string, 2)}
			p.SetID(id)
			registerWireProxy(c, p)
			roundtrip(t, c)
			var handle uint32
			for len(p.events) > 0 {
				if ev := <-p.events; ev[0] == ext.ExtWorkspaceManagerV1EventWorkspace {
					handle = ev[1]
				}
			}
			if handle == 0 {
				t.Fatal("no workspace handle")
			}
			requestProtocol(t, c, handle, ext.ExtWorkspaceHandleV1RequestActivate)
			roundtrip(t, c)
			var m *workspaceManager
			if !s.display.Do(func() {
				m = s.workspaceManagers[0]
				if len(m.pending) != 1 {
					t.Error("activation was not queued")
				}
			}) {
				t.Fatal("display stopped")
			}
			if name == "stop then revoke" {
				requestProtocol(t, c, id, ext.ExtWorkspaceManagerV1RequestStop)
				roundtrip(t, c)
				setPermissions(t, s, permStore(t, ""), true)
				requestProtocol(t, c, handle, ext.ExtWorkspaceHandleV1RequestActivate)
			} else {
				setPermissions(t, s, permStore(t, ""), false)
				requestProtocol(t, c, id, ext.ExtWorkspaceManagerV1RequestCommit)
			}
			roundtrip(t, c)
			if !s.display.Do(func() {
				if len(m.pending) != 0 || (name == "stop then revoke" && len(m.handles) != 0) {
					t.Errorf("manager retains %d pending activations and %d handles", len(m.pending), len(m.handles))
				}
			}) {
				t.Fatal("display stopped")
			}
			for len(events) > 0 {
				if ev, ok := (<-events).(ports.WorkspaceActivate); ok {
					t.Fatalf("unauthorized workspace activation: %v", ev)
				}
			}
		})
	}
}
