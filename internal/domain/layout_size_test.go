package domain

import (
	"testing"
	"unsafe"
)

func TestHotStructSizes(t *testing.T) {
	if unsafe.Sizeof(int(0)) != 8 {
		t.Skip("64-bit layout check")
	}
	if got := unsafe.Sizeof(SurfaceContent{}); got > 248 {
		t.Errorf("SurfaceContent size = %d, want <= 248", got)
	}
	if got := unsafe.Sizeof(SceneWindow{}); got > 136 {
		t.Errorf("SceneWindow size = %d, want <= 136", got)
	}
}
