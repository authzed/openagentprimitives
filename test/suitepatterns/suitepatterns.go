// Package suitepatterns is the one place that decides which packages each of
// the three ship-gate suites runs.
//
// The magefile's test:unit, test:integration and test:e2e targets ask this
// package what to pass to `go test`, and the guard tests here check the same
// answers against the module's own test files. Neither side keeps its own
// copy, so the two cannot drift apart.
//
// A build-tagged test is invisible wherever its tag is not set: `go test`
// without the tag does not compile the file at all, and a tagged run that does
// not name the file's package never sees it. A test in that position reports
// nothing — it is not red, it is absent — which is how an integration test
// under cmd/ sat outside CI with a comment explaining how to run it by hand.
//
// test:unit runs every root. test:integration runs the packages
// SelectIntegration finds, discovered from the tree each time it runs.
// test:e2e runs a short list of subtrees.
package suitepatterns

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// Unit is what test:unit runs, with no build tags: every directory of the
// module that holds Go packages with tests. A new top-level directory with
// tests in it has to be added here; the guard test fails until it is.
func Unit() []string {
	return []string{"./pkg/...", "./internal/...", "./cmd/...", "./test/...", "./toolkits/..."}
}

// E2E is what test:e2e runs under -tags=e2e.
//
// This is a list of subtrees: the e2e packages boot an envtest control plane
// and a SpiceDB container each, and the tier is sized for those packages
// alone. An e2e-tagged test outside these subtrees needs its subtree added
// here; the guard test fails until it is.
func E2E() []string {
	return []string{"./test/e2e/...", "./pkg/channels/channelsd/e2e/..."}
}

// Suite is one ship-gate suite: the build tags it sets and the package
// patterns it runs.
type Suite struct {
	// Target is the mage target, for messages.
	Target string
	// Tags are the build tags the target passes to `go test`.
	Tags []string
	// Patterns are the package patterns the target passes to `go test`.
	Patterns []string
}

// Suites lists the three ship-gate suites for a module whose integration
// packages have been selected.
func Suites(integration Selection) []Suite {
	return []Suite{
		{Target: "test:unit", Patterns: Unit()},
		{Target: "test:integration", Tags: integrationTags, Patterns: integration.Patterns()},
		{Target: "test:e2e", Tags: []string{"e2e"}, Patterns: E2E()},
	}
}

// Unreached returns one line for every test file that no suite both compiles,
// by its build tags, and selects, by its package. Such a file is run by
// nothing.
func Unreached(m *Module, suites []Suite) []string {
	var out []string
	for _, f := range m.TestFiles() {
		dir := path.Dir(f.Path)
		reached := false
		var compiledBy []string
		for _, s := range suites {
			if !f.CompiledUnder(s.Tags) {
				continue
			}
			if Covers(s.Patterns, dir) {
				reached = true
				break
			}
			compiledBy = append(compiledBy, s.Target)
		}
		if reached {
			continue
		}
		why := "no suite sets build tags that compile it"
		if len(compiledBy) > 0 {
			why = fmt.Sprintf("compiled only by %s, which does not run ./%s", strings.Join(compiledBy, ", "), dir)
		}
		out = append(out, f.Path+": "+why)
	}
	sort.Strings(out)
	return out
}

// Covers reports whether one of patterns selects the package in dir, a
// slash-separated directory relative to the module root ("cmd/oap").
//
// It understands the two shapes the suites use: "./x/..." selects x and
// everything below it, and "./x" selects x alone.
func Covers(patterns []string, dir string) bool {
	dir = path.Clean(dir)
	for _, p := range patterns {
		if base, ok := strings.CutSuffix(p, "/..."); ok {
			base = path.Clean(base)
			if base == "." || dir == base || strings.HasPrefix(dir, base+"/") {
				return true
			}
			continue
		}
		if path.Clean(p) == dir {
			return true
		}
	}
	return false
}
