//go:build desktopvm && darwin && arm64 && cgo

package vz

import (
	"context"
	"os"
	"testing"

	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
)

func TestAcceptanceObserveDomainRejectsIncompleteOrMismatchedLedger(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	ownership := host.Ownership{Directory: dir, Handle: "fixture", Token: "synthetic"}
	require.NoError(t, saveDomain(domainRecord{Version: 1, Ownership: ownership}))
	_, err := AcceptanceObserveDomain(context.Background(), ownership)
	require.ErrorContains(t, err, "not yet complete")
	ownership.Token = "different"
	_, err = AcceptanceObserveDomain(context.Background(), ownership)
	require.ErrorContains(t, err, "ownership token/path mismatch")
}
