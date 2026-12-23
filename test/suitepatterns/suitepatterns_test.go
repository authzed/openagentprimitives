package suitepatterns

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/build/constraint"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scanModule scans the module this test lives in.
func scanModule(t *testing.T) (root string, m *Module) {
	t.Helper()
	root, err := ModuleRoot(".")
	require.NoError(t, err)
	m, err = Scan(root)
	require.NoError(t, err)
	// A scan that found nothing would let every check below pass for the
	// wrong reason.
	require.Greater(t, len(m.TestFiles()), 1000,
		"the scan from %s found almost no test files; it is not looking at the module", root)
	return root, m
}

// writeModule lays a throwaway module out in a temp directory. files maps a
// slash-separated path to its content.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module example.test/mod\n\ngo 1.24\n"
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	return root
}

// TestEveryTestFileIsReachedByASuite walks the whole module and fails for any
// test file that no ship-gate suite both compiles and selects.
//
// A file is compiled by a suite when its //go:build line holds under that
// suite's tags, and selected when the suite runs its package. The file needs
// one suite that does both. That is the difference between a test that is red
// and a test that does not exist as far as CI is concerned.
//
// It is also the proof that narrowing test:integration to the selected
// packages loses nothing by build tag: a test file in a package the selection
// leaves out has to be compiled and run by test:unit, or it is listed here.
func TestEveryTestFileIsReachedByASuite(t *testing.T) {
	_, m := scanModule(t)
	sel, err := SelectIntegration(m)
	require.NoError(t, err)

	assert.Empty(t, Unreached(m, Suites(sel)),
		"these test files are run by no ship-gate suite, so CI never executes them. "+
			"Add the package's root or subtree to the matching list in test/suitepatterns")
}

// TestIntegrationSelectionAgreesWithTheGoTool checks the selection against a
// second opinion. The selection reads //go:build lines itself; this asks `go
// list` which test files each package has with and without the integration
// tag, and requires every package that gains one to be selected.
//
// Without it, a build constraint the scan misreads would drop a package from
// test:integration, and the other guard, which trusts the same reading, would
// agree.
func TestIntegrationSelectionAgreesWithTheGoTool(t *testing.T) {
	root, m := scanModule(t)
	sel, err := SelectIntegration(m)
	require.NoError(t, err)

	plain := goListTestFiles(t, root, "")
	tagged := goListTestFiles(t, root, "integration")
	require.NotEmpty(t, tagged, "go list returned no packages")

	var missing []string
	tagOnly := 0
	for dir, files := range tagged {
		without := plain[dir]
		for f := range files {
			if without[f] {
				continue
			}
			tagOnly++
			if _, ok := sel.Why[dir]; !ok {
				missing = append(missing, dir+"/"+f)
			}
		}
	}
	sort.Strings(missing)
	require.NotZero(t, tagOnly, "go list found no test file that only the integration tag compiles")
	assert.Empty(t, missing,
		"go list says these test files are compiled only under the integration tag, "+
			"and test:integration would not run their packages")
}

// TestEnvironmentDependentTestsAreSelected checks the other half of the
// selection against the go tool. The selection follows imports itself to find
// untagged tests that depend on the environment test:integration sets; this
// asks `go list` for the real dependencies of every package's tests and
// requires each one that links a package reading that environment to be
// selected.
//
// These are the tests test:unit compiles and then skips, such as the ones that
// start a database only when AP_TEST_POSTGRES says so. Dropped from the
// selection they would still be green everywhere, having run nowhere.
func TestEnvironmentDependentTestsAreSelected(t *testing.T) {
	root, m := scanModule(t)
	sel, err := SelectIntegration(m)
	require.NoError(t, err)

	// The packages that read the environment: every package of this module
	// with a non-test file naming one of the variables, and the outside
	// packages known to read one.
	readers := map[string]bool{}
	for _, ext := range externalEnvReaders {
		readers[ext] = true
	}
	for dir, files := range m.Dirs {
		for _, f := range files {
			if !f.Test && f.CompiledUnder(integrationTags) && len(f.ReadsEnv) > 0 {
				readers[m.ImportPath+"/"+dir] = true
			}
		}
	}
	require.Greater(t, len(readers), len(externalEnvReaders),
		"no package of the module names a variable in IntegrationEnv; the scan is not finding them")

	cmd := exec.Command("go", "list", "-test", "-tags=integration", "-json=ImportPath,ForTest,Deps", "./...")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "go list: %s", stderr.String())

	var missing []string
	dependent := 0
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			ImportPath string
			ForTest    string
			Deps       []string
		}
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		// Only the test variants of a package: "p [p.test]" and
		// "p_test [p.test]", which carry the package under test in ForTest.
		if p.ForTest == "" {
			continue
		}
		reads := readers[p.ForTest]
		for _, dep := range p.Deps {
			// A dependency rebuilt for the test is listed as "q [p.test]".
			reads = reads || readers[strings.SplitN(dep, " ", 2)[0]]
		}
		if !reads {
			continue
		}
		dependent++
		dir, ok := m.dirOf(p.ForTest)
		require.True(t, ok, "%s is not in this module", p.ForTest)
		if _, selected := sel.Why[dir]; !selected {
			missing = append(missing, dir)
		}
	}
	sort.Strings(missing)
	require.NotZero(t, dependent, "go list found no test that depends on the integration environment")
	assert.Empty(t, missing,
		"the tests of these packages link a package that reads the environment test:integration sets, "+
			"and test:integration would not run them")
}

// goListTestFiles returns, per package directory relative to root, the test
// files `go list` reports under one build tag ("" for none).
func goListTestFiles(t *testing.T, root, tag string) map[string]map[string]bool {
	t.Helper()
	args := []string{"list", "-json=Dir,TestGoFiles,XTestGoFiles"}
	if tag != "" {
		args = append(args, "-tags="+tag)
	}
	cmd := exec.Command("go", append(args, "./...")...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "go list: %s", stderr.String())

	got := map[string]map[string]bool{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			Dir          string
			TestGoFiles  []string
			XTestGoFiles []string
		}
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		rel, err := filepath.Rel(root, p.Dir)
		require.NoError(t, err)
		files := map[string]bool{}
		for _, f := range append(p.TestGoFiles, p.XTestGoFiles...) {
			files[f] = true
		}
		got[filepath.ToSlash(rel)] = files
	}
	return got
}

// TestSelectIntegration pins which packages the selection keeps, over a
// throwaway module with one package per case.
func TestSelectIntegration(t *testing.T) {
	const untagged = "package p\n"
	root := writeModule(t, map[string]string{
		"tagged/a_test.go":       "//go:build integration\n\npackage p\n",
		"either/a_test.go":       "//go:build integration || e2e\n\npackage p\n",
		"e2eonly/a_test.go":      "//go:build e2e\n\npackage p\n",
		"unitonly/a_test.go":     "//go:build !integration && !e2e\n\npackage p\n",
		"plain/a_test.go":        untagged,
		"plain/a.go":             untagged,
		"namesenv/a_test.go":     "package p\n\nimport \"os\"\n\nvar _ = os.Getenv(\"" + EnvtestAssets + "\")\n",
		"envtest/a_test.go":      "package p\n\nimport _ \"sigs.k8s.io/controller-runtime/pkg/envtest\"\n",
		"helper/h.go":            "package helper\n\nconst Mode = \"" + IntegrationEnv()[1] + "\"\n",
		"wrapper/w.go":           "package wrapper\n\nimport _ \"example.test/mod/helper\"\n",
		"viahelper/a_test.go":    "package p\n\nimport _ \"example.test/mod/helper\"\n",
		"viawrapper/a_test.go":   "package p_test\n\nimport _ \"example.test/mod/wrapper\"\n",
		"ownsource/a.go":         "package p\n\nimport _ \"example.test/mod/wrapper\"\n",
		"ownsource/a_test.go":    untagged,
		"e2ehelper/h.go":         "//go:build e2e\n\npackage e2ehelper\n\nconst Mode = \"" + EnvtestAssets + "\"\n",
		"e2ehelper/doc.go":       "package e2ehelper\n",
		"viae2ehelper/a_test.go": "package p\n\nimport _ \"example.test/mod/e2ehelper\"\n",
		"testdata/x/a_test.go":   "//go:build integration\n\npackage p\n",
		"nested/go.mod":          "module example.test/nested\n",
		"nested/a_test.go":       "//go:build integration\n\npackage p\n",
	})
	m, err := Scan(root)
	require.NoError(t, err)
	sel, err := SelectIntegration(m)
	require.NoError(t, err)

	cases := []struct {
		name string
		dir  string
		want bool
	}{
		{name: "integration-tagged test: selected", dir: "tagged", want: true},
		{name: "test tagged integration or e2e: selected", dir: "either", want: true},
		{name: "e2e-tagged test only: not selected", dir: "e2eonly", want: false},
		{name: "test excluded by the integration tag: not selected", dir: "unitonly", want: false},
		{name: "untagged test with no use of the environment: not selected", dir: "plain", want: false},
		{name: "untagged test naming an environment variable: selected", dir: "namesenv", want: true},
		{name: "untagged test importing envtest: selected", dir: "envtest", want: true},
		{name: "untagged test importing a package that names a variable: selected", dir: "viahelper", want: true},
		{name: "untagged external test reaching one through two imports: selected", dir: "viawrapper", want: true},
		{name: "untagged test whose own package imports one: selected", dir: "ownsource", want: true},
		{name: "untagged test importing a package whose only use is in an e2e file: not selected", dir: "viae2ehelper", want: false},
		{name: "helper package with no tests: not selected", dir: "helper", want: false},
		{name: "testdata directory: not scanned", dir: "testdata/x", want: false},
		{name: "nested module: not scanned", dir: "nested", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			why, got := sel.Why[tc.dir]
			assert.Equal(t, tc.want, got, "reason given: %q", why)
		})
	}
	assert.Contains(t, sel.Patterns(), "./tagged", "patterns are written the way go test takes them")
}

// TestSelectIntegration_NothingFoundIsAnError pins the fail-loud half: a scan
// that turns up no integration package must stop the target, because `go
// test` over an empty package list would report success.
func TestSelectIntegration_NothingFoundIsAnError(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{name: "module with no Go files: error", files: map[string]string{}},
		{name: "module with only untagged tests: error", files: map[string]string{"plain/a_test.go": "package p\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Scan(writeModule(t, tc.files))
			require.NoError(t, err)
			sel, err := SelectIntegration(m)
			require.Error(t, err)
			assert.Empty(t, sel.Patterns())
		})
	}
}

// TestScan_UnreadableInputIsAnError pins that the scan stops on what it cannot
// read, where skipping would leave a package out of the selection silently.
func TestScan_UnreadableInputIsAnError(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{name: "file that does not parse: error", files: map[string]string{"p/a_test.go": "not go\n"}},
		{name: "malformed build constraint: error", files: map[string]string{"p/a_test.go": "//go:build integration &&\n\npackage p\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Scan(writeModule(t, tc.files))
			assert.Error(t, err)
		})
	}
	t.Run("directory with no go.mod: error", func(t *testing.T) {
		_, err := Scan(t.TempDir())
		assert.Error(t, err)
	})
}

// TestCheckIntegrationEnv pins that the target cannot set a variable the
// selection has not been told about.
func TestCheckIntegrationEnv(t *testing.T) {
	known := map[string]string{}
	for _, name := range IntegrationEnv() {
		known[name] = "x"
	}
	assert.NoError(t, CheckIntegrationEnv(known), "every listed variable is accepted")
	assert.NoError(t, CheckIntegrationEnv(nil), "no variables is accepted")

	known["AP_TEST_SOMETHING_NEW"] = "x"
	err := CheckIntegrationEnv(known)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AP_TEST_SOMETHING_NEW")
}

// TestCompiledUnder pins how a //go:build line is read against a suite's tags.
func TestCompiledUnder(t *testing.T) {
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
			var f File
			if tc.constraint != "" {
				var err error
				f.Constraint, err = constraint.Parse("//go:build " + tc.constraint)
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, f.CompiledUnder(tc.tags))
		})
	}
}

// TestCovers pins the pattern matching the guards depend on.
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

// TestUnreached pins what the reachability guard reports, on a module small
// enough to read.
func TestUnreached(t *testing.T) {
	root := writeModule(t, map[string]string{
		"pkg/a/a_test.go":     "package p\n",
		"pkg/b/b_test.go":     "//go:build integration\n\npackage p\n",
		"cmd/c/c_test.go":     "//go:build integration\n\npackage p\n",
		"cmd/d/d_test.go":     "//go:build e2e\n\npackage p\n",
		"elsewhere/e_test.go": "package p\n",
	})
	m, err := Scan(root)
	require.NoError(t, err)
	suites := []Suite{
		{Target: "test:unit", Patterns: []string{"./pkg/...", "./cmd/..."}},
		{Target: "test:integration", Tags: []string{"integration"}, Patterns: []string{"./pkg/b"}},
	}
	got := strings.Join(Unreached(m, suites), "\n")
	assert.NotContains(t, got, "pkg/a/", "an untagged test in a unit root is reached")
	assert.NotContains(t, got, "pkg/b/", "a tagged test in a package its suite runs is reached")
	assert.Contains(t, got, "cmd/c/c_test.go: compiled only by test:integration, which does not run ./cmd/c")
	assert.Contains(t, got, "cmd/d/d_test.go: no suite sets build tags that compile it")
	assert.Contains(t, got, "elsewhere/e_test.go: compiled only by test:unit, test:integration")
}
