// Package suitepatterns is the one place the package patterns of the three
// ship-gate suites are written down.
//
// The magefile's test:unit, test:integration and test:e2e targets pass these
// lists to `go test`, and this package's guard test reads the same lists to
// check that every test file in the module is reached by a suite that compiles
// it. Neither side keeps its own copy, so the two cannot drift apart.
//
// A build-tagged test is invisible wherever its tag is not set: `go test`
// without the tag does not compile the file at all, and a tagged run that does
// not name the file's package never sees it. A test in that position reports
// nothing — it is not red, it is absent — which is how an integration test
// under cmd/ sat outside CI with a comment explaining how to run it by hand.
package suitepatterns

import (
	"path"
	"strings"
)

// allRoots is every directory of the module that holds Go packages with tests.
// A new top-level directory with tests in it has to be added here; the guard
// test fails until it is.
var allRoots = []string{"./pkg/...", "./internal/...", "./cmd/...", "./test/...", "./toolkits/..."}

// Unit is what test:unit runs, with no build tags.
func Unit() []string { return append([]string(nil), allRoots...) }

// Integration is what test:integration runs under -tags=integration.
//
// It is every root rather than a list of the packages known to hold
// integration tests, so a tagged test added anywhere is picked up without
// anyone remembering to register its package.
func Integration() []string { return append([]string(nil), allRoots...) }

// E2E is what test:e2e runs under -tags=e2e.
//
// Unlike the other two this is a list of subtrees: the e2e packages boot an
// envtest control plane and a SpiceDB container each, and the tier is sized for
// those packages alone. An e2e-tagged test outside these subtrees needs its
// subtree added here; the guard test fails until it is.
func E2E() []string {
	return []string{"./test/e2e/...", "./pkg/channels/channelsd/e2e/...", "./internal/cmd/authzd/..."}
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

// Suites lists the three ship-gate suites.
func Suites() []Suite {
	return []Suite{
		{Target: "test:unit", Patterns: Unit()},
		{Target: "test:integration", Tags: []string{"integration"}, Patterns: Integration()},
		{Target: "test:e2e", Tags: []string{"e2e"}, Patterns: E2E()},
	}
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
