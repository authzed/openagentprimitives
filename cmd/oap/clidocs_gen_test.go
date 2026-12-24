package main

import (
	"bytes"
	"errors"
	"io/fs"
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
// package's directory (the working directory `go test` runs it in). It names
// the same directory as cliDocsDir in magefiles/clidocs.go, which is
// build-tagged and cannot be imported; keep the two in step by hand.
const committedCLIDocsDir = "../../site/content/docs"

// TestCLIReferenceIsCurrent fails when the committed CLI reference differs
// from what the command tree generates now, including a committed page for a
// family that no longer exists.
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

	stale, err := staleDocs(fresh, committedCLIDocsDir)
	require.NoError(t, err)
	assert.Empty(t, stale,
		"the committed CLI reference is out of date for these pages; run `mage docs:cli` (it also deletes orphaned pages) and commit the result")
}

// staleDocs compares a freshly generated CLI reference against a committed
// one. It reports every generated page that is missing or differs in
// committed, and every page in committed that the generator owns
// (clidocs.Owns) but no longer writes. Other pages in committed are ignored.
func staleDocs(fresh, committed string) ([]string, error) {
	entries, err := os.ReadDir(fresh)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("the generator wrote nothing; this check would pass vacuously")
	}

	var stale []string
	generated := map[string]bool{}
	for _, e := range entries {
		generated[e.Name()] = true
		want, err := os.ReadFile(filepath.Join(fresh, e.Name()))
		if err != nil {
			return nil, err
		}
		got, err := os.ReadFile(filepath.Join(committed, e.Name()))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			stale = append(stale, e.Name()+" (not committed)")
		case err != nil:
			return nil, err
		case !bytes.Equal(got, want):
			stale = append(stale, e.Name())
		}
	}

	committedEntries, err := os.ReadDir(committed)
	if err != nil {
		return nil, err
	}
	for _, e := range committedEntries {
		if !e.IsDir() && clidocs.Owns(e.Name()) && !generated[e.Name()] {
			stale = append(stale, e.Name()+" (orphaned: delete it)")
		}
	}
	return stale, nil
}

func TestStaleDocs(t *testing.T) {
	writeFiles := func(t *testing.T, dir string, files map[string]string) {
		t.Helper()
		for name, body := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
		}
	}
	generated := map[string]string{
		"cli-reference.mdx": "---\norder: 2700\n---\n",
		"oap-agent.mdx":     "---\norder: 2710\n---\n",
		"oap-class.mdx":     "---\norder: 2720\n---\n",
	}

	cases := []struct {
		name      string
		committed map[string]string
		want      []string
	}{
		{
			name:      "identical copy: nothing reported",
			committed: map[string]string{},
			want:      nil,
		},
		{
			name: "orphaned page, mutated order, unrelated crd page: orphan and mutation reported, crd page ignored",
			committed: map[string]string{
				"oap-removed.mdx": "---\norder: 2730\n---\n",
				"oap-class.mdx":   "---\norder: 2730\n---\n",
				"crd-x.mdx":       "---\norder: 2600\n---\n",
			},
			want: []string{"oap-class.mdx", "oap-removed.mdx (orphaned: delete it)"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fresh, committed := t.TempDir(), t.TempDir()
			writeFiles(t, fresh, generated)
			writeFiles(t, committed, generated)
			writeFiles(t, committed, tc.committed)

			got, err := staleDocs(fresh, committed)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, got)
		})
	}

	t.Run("generated page missing from committed: reported as not committed", func(t *testing.T) {
		fresh, committed := t.TempDir(), t.TempDir()
		writeFiles(t, fresh, generated)
		writeFiles(t, committed, map[string]string{"cli-reference.mdx": generated["cli-reference.mdx"], "oap-agent.mdx": generated["oap-agent.mdx"]})

		got, err := staleDocs(fresh, committed)
		require.NoError(t, err)
		assert.Equal(t, []string{"oap-class.mdx (not committed)"}, got)
	})
}
