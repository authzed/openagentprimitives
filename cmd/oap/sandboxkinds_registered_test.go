package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/registry"
)

func TestDesktopSandboxKindRegistered(t *testing.T) {
	_, ok := registry.Get("desktop-vm")
	require.True(t, ok, "CLI and Desktop installer need host resource metadata registered")
	require.False(t, registry.UsesClusterResources("desktop-vm"), "registered host resources must be excluded from node capacity fitting")
}
