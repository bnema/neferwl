package core_test

import (
	"testing"

	"github.com/bnema/neferwl/internal/core"
	"github.com/stretchr/testify/require"
)

// The default binds the help tests copy are the config's defaults.
func TestHelpDefaultsMatchConfig(t *testing.T) {
	require.Equal(t, scrollDefaults().Binds, core.HelpDefaultBinds())
}
