package core

import (
	"os"
	"testing"
)

// TestMain drops the developer's TERMINAL: the config defaults read it, and
// the tests expect the built-in choice.
func TestMain(m *testing.M) {
	if err := os.Unsetenv("TERMINAL"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
