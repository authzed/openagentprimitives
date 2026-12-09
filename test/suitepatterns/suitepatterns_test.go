package suitepatterns

import (
	"go/build/constraint"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// suiteTags are the build tags that select a suite. Every other tag in a
// constraint (an OS, an architecture, race) is about the machine, not about
// which suite runs the file.
var suiteTags = []string{"integration", "e2e"}

// TestEveryTestFileIsReachedByASuite walks the whole module and fails for any
// test file that no ship-gate suite both compiles and selects.
//
// A file is compiled by a suite when its //go:build line holds under that
// suite's tags, and selected when its package matches one of the suite's
// patterns. The file needs one suite that does both. That is the difference
// between a test that is red and a test that does not exist as far as CI is
// concerned: an integration-tagged test in a package test:integration never
// names is skipped by test:unit for its tag and by test:integration for its
// path, and nothing anywhere says so.
//
// The walk starts at the module root rather than at a list of known
// directories, because a scan pointed at the roots someone remembered is the
// same mistake as the one it is guarding against. A test file in a top-level
// directory no suite names fails here too.
func TestEveryTestFileIsReachedByASuite(t *testing.T) {
	root := moduleRoot(t)
	suites := Suites()

	var unreached []string
	seen := 0
	require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && skipDir(p, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		expr, err := buildConstraint(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		dir := filepath.ToSlash(filepath.Dir(rel))
		seen++

		var compiledBy []string
		for _, s := range suites {
			if !compiles(expr, s.Tags) {
				continue
			}
			if Covers(s.Patterns, dir) {
				return nil
			}
			compiledBy = append(compiledBy, s.Target)
		}
		why := "no suite sets build tags that compile it"
		if len(compiledBy) > 0 {
			why = "compiled only by " + strings.Join(compiledBy, ", ") + ", whose patterns do not include ./" + dir
		}
		unreached = append(unreached, rel+": "+why)
		return nil
	}))

	// A walk that found nothing would pass for the wrong reason.
	require.Greater(t, seen, 1000, "the walk from %s found almost no test files; it is not looking at the module", root)

	sort.Strings(unreached)
	assert.Empty(t, unreached,
		"these test files are run by no ship-gate suite, so CI never executes them. "+
			"Add the package's root or subtree to the matching list in test/suitepatterns")
}

// TestCompiles pins how a //go:build line is read against a suite's tags.
func TestCompiles(t *testing.T) {
	cases := []struct {
		name       string
		constraint string
		tags       []string
		want       bool
	}{
		{name: "no constraint: compiled by every suite", constraint: "", tags: nil, want: true},
		{name: "integration tag under no tags: not compiled", constraint: "integration", tags: nil, want: false},
		{name: "integration tag under integration: compiled", constraint: "integration", tags: []string{"integration"}, want: true},
		{name: "integration tag under e2e: not compiled", constraint: "integration", tags: []string{"e2e"}, want: false},
		{name: "either tag under e2e: compiled", constraint: "integration || e2e", tags: []string{"e2e"}, want: true},
		{name: "neither tag under no tags: compiled", constraint: "!integration && !e2e", tags: nil, want: true},
		{name: "neither tag under integration: not compiled", constraint: "!integration && !e2e", tags: []string{"integration"}, want: false},
		{name: "platform tag alone: compiled on the platform that has it", constraint: "darwin && arm64", tags: nil, want: true},
		{name: "negated platform tag alone: compiled on a platform without it", constraint: "!linux", tags: nil, want: true},
		{name: "platform and suite tag, suite tag missing: not compiled", constraint: "linux && e2e", tags: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var expr constraint.Expr
			if tc.constraint != "" {
				var err error
				expr, err = constraint.Parse("//go:build " + tc.constraint)
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, compiles(expr, tc.tags))
		})
	}
}

// TestCovers pins the pattern matching the guard depends on.
func TestCovers(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		dir      string
		want     bool
	}{
		{name: "tree pattern: covers its own directory", patterns: []string{"./cmd/..."}, dir: "cmd", want: true},
		{name: "tree pattern: covers a nested package", patterns: []string{"./cmd/..."}, dir: "cmd/oap/internal/installcmd", want: true},
		{name: "tree pattern: does not cover a sibling root", patterns: []string{"./pkg/..."}, dir: "cmd/oap", want: false},
		{name: "tree pattern: does not cover a directory sharing its prefix", patterns: []string{"./test/e2e/..."}, dir: "test/e2efoo", want: false},
		{name: "single package: covers that package", patterns: []string{"./cmd/oap/"}, dir: "cmd/oap", want: true},
		{name: "single package: does not cover a package below it", patterns: []string{"./cmd/oap"}, dir: "cmd/oap/internal/kube", want: false},
		{name: "whole module: covers everything", patterns: []string{"./..."}, dir: "anything/at/all", want: true},
		{name: "no patterns: covers nothing", patterns: nil, dir: "pkg", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Covers(tc.patterns, tc.dir))
		})
	}
}

// compiles reports whether a file with this build constraint is compiled when
// a suite sets tags. A nil expr is a file with no constraint.
//
// Tags that do not select a suite are tried both ways, all present and all
// absent, and the file counts as compiled if either holds: `darwin && arm64`
// and `!linux` are both files some machine builds, and which machine is not
// this test's question.
func compiles(expr constraint.Expr, tags []string) bool {
	if expr == nil {
		return true
	}
	for _, others := range []bool{true, false} {
		if expr.Eval(func(tag string) bool {
			if slices.Contains(suiteTags, tag) {
				return slices.Contains(tags, tag)
			}
			return others
		}) {
			return true
		}
	}
	return false
}

// buildConstraint returns the //go:build expression of a Go file, or nil when
// it has none. Only the header is read: a constraint has to precede the package
// clause.
func buildConstraint(file string) (constraint.Expr, error) {
	src, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if constraint.IsGoBuild(line) {
			return constraint.Parse(line)
		}
		if strings.HasPrefix(line, "package ") {
			break
		}
	}
	return nil, nil
}

// skipDir reports whether the go tool would not look for packages in dir:
// names starting with "." or "_", testdata, vendor, and any directory that is
// its own module. node_modules is skipped for speed; it holds no Go the module
// builds.
func skipDir(dir, name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return true
	}
	if name == "testdata" || name == "vendor" || name == "node_modules" {
		return true
	}
	_, err := os.Stat(filepath.Join(dir, "go.mod"))
	return err == nil
}

// moduleRoot walks up from the working directory to the directory holding
// go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "no go.mod above the working directory")
		dir = parent
	}
}
