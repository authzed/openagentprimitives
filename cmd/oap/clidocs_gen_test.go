package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/gen/clidocs"
)

// TestGenerateCLIReference regenerates the site's CLI reference from the
// live oap command tree. It is the gated driver for pkg/gen/clidocs (NewRootCmd
// is in package main and can't be imported there). Runs only when
// OAP_GEN_CLI_DOCS names an output dir — `mage docs:cli` sets it; a normal
// `go test ./cmd/oap/` skips it.
func TestGenerateCLIReference(t *testing.T) {
	out := os.Getenv("OAP_GEN_CLI_DOCS")
	if out == "" {
		t.Skip("set OAP_GEN_CLI_DOCS=<dir> to (re)generate the CLI reference MDX")
	}
	if err := clidocs.Generate(NewRootCmd(), out); err != nil {
		t.Fatalf("clidocs.Generate: %v", err)
	}
	t.Logf("clidocs: wrote CLI reference to %s", out)
}

// committedCLIDocsDir is where `mage docs:cli` writes, relative to this
// package's directory (the working directory `go test` runs it in).
const committedCLIDocsDir = "../../site/content/docs"

// TestCLIReferenceIsCurrent fails when the committed CLI reference differs
// from what the command tree generates now.
//
// A page's position in the docs is its family's index among the families
// sorted by name, so adding one command family renumbers every page after it.
// Two changes that each add a family and each regenerate against their own
// base merge cleanly as text and leave the pages wrong: two of them shared one
// position, and every later page was off by one, until this check existed.
// The generator was never at fault; nothing noticed its output was stale.
//
// Run `mage docs:cli` to fix a failure, and commit the result.
func TestCLIReferenceIsCurrent(t *testing.T) {
	fresh := t.TempDir()
	require.NoError(t, clidocs.Generate(NewRootCmd(), fresh))

	entries, err := os.ReadDir(fresh)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "the generator wrote nothing; this check would pass vacuously")

	var stale []string
	for _, e := range entries {
		want, err := os.ReadFile(filepath.Join(fresh, e.Name()))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(committedCLIDocsDir, e.Name()))
		if err != nil {
			if os.IsNotExist(err) {
				stale = append(stale, e.Name()+" (not committed)")
				continue
			}
			require.NoError(t, err)
		}
		if !bytes.Equal(got, want) {
			stale = append(stale, e.Name())
		}
	}
	assert.Empty(t, stale,
		"the committed CLI reference is out of date for these pages; run `mage docs:cli` and commit the result")
}
