//go:build darwin && arm64

package desktopcmd

import (
	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"io"
	"path/filepath"
	"testing"
)

func TestDesktopInstallConfigWithoutGraphiti(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		s := &desktopState{withoutGraphiti: disabled}
		g := &apcmd.Globals{}
		cfg := s.installConfig(io.Discard, g)
		assert.Equal(t, disabled, cfg.WithoutGraphiti)
		assert.Same(t, g, cfg.G)
		assert.True(t, cfg.ImagesPrebaked)
		assert.True(t, cfg.WithoutBuilder)
		assert.Equal(t, "desktop", cfg.Strat.Key())
	}
}

func TestWithoutGraphitiRejectsPersistentSupport(t *testing.T) {
	persistent := filepath.Join(t.TempDir(), "persistent")
	options := desktopOptions{WithoutGraphiti: true, Support: persistent}
	require.NoError(t, validateDesktopOptions(options))
	_, err := resolveIsolatedSupport(options.Support, persistent)
	require.ErrorContains(t, err, "persistent Desktop directory")
}
