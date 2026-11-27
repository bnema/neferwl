package drm

import (
	"context"
	"slices"
	"testing"

	"github.com/bnema/neferwl/internal/adapters/logging"
	"github.com/bnema/neferwl/internal/domain"
)

func swapMonitor(id byte) Monitor {
	return parseEDID(fingerprintEDID([10]byte{0x10, 0xac, id, 1, 2, 3, 4, 5, 1, 30}))
}

// runningCard drives DP-1 with monitor, last matched to KMS EDID blob.
func runningCard(t *testing.T, monitor Monitor, blob uint32) (*Card, *mockkms, *mockmonitorReader, *Output) {
	t.Helper()
	k := newMockkms(t)
	reader := newMockmonitorReader(t)
	o := &Output{monitor: monitor, primary: &plane{id: 50}, mode: modeInfo{HDisplay: 1920, VDisplay: 1080, VRefresh: 60}, expansionPeak: make(chan float64, 1)}
	o.conn.name = "DP-1"
	o.hdr.settings = domain.OutputHDRSettings{}.Normalized()
	c := &Card{k: k, monitors: reader, info: domain.GPUInfo{Path: "/dev/dri/card1"}, log: logging.For(context.Background(), "drm"),
		outputs: map[string]*Output{"DP-1": o}, edidBlobs: map[string]uint32{"DP-1": blob}, monitorChanges: map[string]monitorCheck{}, taken: map[uint32]bool{}}
	return c, k, reader, o
}

func scanConnector(t *testing.T, c *Card, k *mockkms, o *Output, blob uint32) ScanResult {
	t.Helper()
	k.EXPECT().resources().Return([]uint32{30}, []uint32{40}, nil).Once()
	k.EXPECT().connector(uint32(40)).Return(connector{id: 40, name: "DP-1", connected: true, modes: []modeInfo{o.mode}, edidBlob: blob}, nil).Once()
	r, err := c.Scan()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestScanSwappedMonitorRetiresOutput(t *testing.T) {
	old, next := swapMonitor(1), swapMonitor(2)
	c, k, reader, o := runningCard(t, old, 5)
	reader.EXPECT().read("/dev/dri/card1", "DP-1").Return(next).Once()
	r := scanConnector(t, c, k, o, 6)
	if !slices.Equal(r.Swapped, []string{"DP-1"}) || len(r.Removed)+len(r.Replaced)+len(r.Added) != 0 {
		t.Fatalf("swap: %+v", r)
	}
	if o.monitor != old {
		t.Fatal("swap mutated the running output's monitor")
	}
	// While the stop is pending, later scans report the swap again without
	// reading (or logging) it: the mock refuses a second read.
	if r = scanConnector(t, c, k, o, 7); !slices.Equal(r.Swapped, []string{"DP-1"}) || len(r.Replaced) != 0 {
		t.Fatalf("pending swap: %+v", r)
	}
	// The stopped output is released; the next scan opens the new monitor.
	c.Release("DP-1")
	if _, ok := c.edidBlobs["DP-1"]; ok {
		t.Fatal("released output kept its EDID blob")
	}
	if _, ok := c.monitorChanges["DP-1"]; ok {
		t.Fatal("released output kept its monitor change")
	}
}

func TestScanSameEDIDBlobSkipsSysfs(t *testing.T) {
	c, k, _, o := runningCard(t, swapMonitor(1), 5)
	// The mock fails the test on any read.
	r := scanConnector(t, c, k, o, 5)
	if len(r.Swapped)+len(r.Removed)+len(r.Replaced)+len(r.Added) != 0 {
		t.Fatalf("unchanged blob: %+v", r)
	}
}

func TestScanKnownMonitorWithoutBlobSkipsSysfs(t *testing.T) {
	// The old EDID was readable; the connector now reports no blob ID.
	c, k, _, o := runningCard(t, swapMonitor(1), 5)
	for range 2 {
		if r := scanConnector(t, c, k, o, 0); len(r.Swapped)+len(r.Removed)+len(r.Replaced) != 0 {
			t.Fatalf("no blob: %+v", r)
		}
	}
}

func TestScanSameMonitorNewBlobRecordsBlob(t *testing.T) {
	monitor := swapMonitor(1)
	c, k, reader, o := runningCard(t, monitor, 5)
	reader.EXPECT().read("/dev/dri/card1", "DP-1").Return(monitor).Once()
	if r := scanConnector(t, c, k, o, 6); len(r.Swapped)+len(r.Replaced) != 0 {
		t.Fatalf("same monitor: %+v", r)
	}
	// The new blob is matched now: no second read.
	if r := scanConnector(t, c, k, o, 6); len(r.Swapped)+len(r.Replaced) != 0 {
		t.Fatalf("matched blob: %+v", r)
	}
}

func TestScanEDIDReadableAfterOpenRestartsOutput(t *testing.T) {
	unknown := Monitor{Make: "Unknown", Model: "Unknown"}
	c, k, reader, o := runningCard(t, unknown, 0)
	reader.EXPECT().read("/dev/dri/card1", "DP-1").Return(unknown).Once()
	if r := scanConnector(t, c, k, o, 0); len(r.Swapped)+len(r.Replaced) != 0 {
		t.Fatalf("still unreadable: %+v", r)
	}
	reader.EXPECT().read("/dev/dri/card1", "DP-1").Return(swapMonitor(1)).Once()
	r := scanConnector(t, c, k, o, 0)
	// Same connector, now identified: a restart keeps core's screen and
	// announces the identity with the same name.
	if !slices.Equal(r.Replaced, []string{"DP-1"}) || len(r.Swapped)+len(r.Removed) != 0 {
		t.Fatalf("identified: %+v", r)
	}
	// Pending restart: reported again without another read.
	if r = scanConnector(t, c, k, o, 0); !slices.Equal(r.Replaced, []string{"DP-1"}) {
		t.Fatalf("pending restart: %+v", r)
	}
}

func TestScanTransientEDIDFailureKeepsOutput(t *testing.T) {
	monitor := swapMonitor(1)
	c, k, reader, o := runningCard(t, monitor, 5)
	reader.EXPECT().read("/dev/dri/card1", "DP-1").Return(Monitor{Make: "Unknown", Model: "Unknown"}).Twice()
	for range 2 {
		if r := scanConnector(t, c, k, o, 6); len(r.Swapped)+len(r.Removed)+len(r.Replaced) != 0 {
			t.Fatalf("transient failure: %+v", r)
		}
	}
	if o.monitor != monitor {
		t.Fatal("transient failure changed the monitor")
	}
	if c.edidBlobs["DP-1"] != 5 {
		t.Fatal("failed read recorded the new blob")
	}
	// A later successful read of the same monitor records the new blob.
	reader.EXPECT().read("/dev/dri/card1", "DP-1").Return(monitor).Once()
	if r := scanConnector(t, c, k, o, 6); len(r.Swapped)+len(r.Replaced) != 0 {
		t.Fatalf("recovered read: %+v", r)
	}
	if c.edidBlobs["DP-1"] != 6 {
		t.Fatalf("blob after successful read: %d", c.edidBlobs["DP-1"])
	}
	if r := scanConnector(t, c, k, o, 6); len(r.Swapped)+len(r.Replaced) != 0 {
		t.Fatalf("matched blob: %+v", r)
	}
}

func TestCompareMonitors(t *testing.T) {
	a, b, none := swapMonitor(1), swapMonitor(2), Monitor{Make: "Unknown", Model: "Unknown"}
	for _, tc := range []struct {
		name     string
		old, now Monitor
		want     monitorCheck
	}{
		{"same", a, a, monitorSame},
		{"swap", a, b, monitorSwapped},
		{"transient", a, none, monitorSame},
		{"identified", none, a, monitorIdentified},
		{"still unknown", none, none, monitorSame},
	} {
		if got := compareMonitors(tc.old, tc.now); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
