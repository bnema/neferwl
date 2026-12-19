package screencast

import "testing"

func TestCloseBeforeRun(t *testing.T) {
	s := New(nil, nil, testLog(&logBuf{}))
	if s.initErr != nil {
		t.Fatal(s.initErr)
	}
	poller := s.poller
	t.Cleanup(func() { _ = s.Close() })
	for range 2 {
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	if err := poller.Close(); err == nil {
		t.Fatal("service Close left the poller open")
	}
}
