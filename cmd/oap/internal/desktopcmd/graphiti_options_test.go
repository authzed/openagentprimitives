package desktopcmd

import (
	"github.com/authzed/openagentprimitives/cmd/oap/internal/apcmd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestWithoutGraphitiFlagRequiresIsolatedSupport(t *testing.T) {
	cmd := NewCmd(&apcmd.Globals{})
	require.NoError(t, cmd.ParseFlags([]string{"--without-graphiti"}))
	enabled, err := cmd.Flags().GetBool("without-graphiti")
	require.NoError(t, err)
	assert.True(t, enabled)
	require.ErrorContains(t, cmd.RunE(cmd, nil), "--without-graphiti requires an isolated --support-dir")
}

func TestWithoutGraphitiOptionsValidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		options   desktopOptions
		wantError bool
	}{
		{"default enabled", desktopOptions{}, false},
		{"missing support rejected", desktopOptions{WithoutGraphiti: true}, true},
		{"relative support rejected", desktopOptions{WithoutGraphiti: true, Support: "relative"}, true},
		{"root support rejected", desktopOptions{WithoutGraphiti: true, Support: "/"}, true},
		{"private support accepted", desktopOptions{WithoutGraphiti: true, Support: t.TempDir()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantError {
				require.Error(t, validateDesktopOptions(tc.options))
			} else {
				require.NoError(t, validateDesktopOptions(tc.options))
			}
		})
	}
	cmd := NewCmd(&apcmd.Globals{})
	value, err := cmd.Flags().GetBool("without-graphiti")
	require.NoError(t, err)
	assert.False(t, value)
}
