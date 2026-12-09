package suitepatterns

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/authzed/openagentprimitives/test/testpostgres"
	"github.com/authzed/openagentprimitives/test/testspicedb"
)

// integrationTags are the build tags test:integration sets.
var integrationTags = []string{"integration"}

// EnvtestAssets is the variable that points envtest at its control-plane
// binaries.
const EnvtestAssets = "KUBEBUILDER_ASSETS"

// IntegrationEnv names every environment variable test:integration sets for
// the tests it runs. The target refuses to set one that is not listed here,
// because this list is how the selection below finds the untagged tests that
// only do their real work inside that target.
func IntegrationEnv() []string {
	return []string{EnvtestAssets, testpostgres.EnvMode, testspicedb.EnvRunID}
}

// CheckIntegrationEnv fails when envs carries a variable IntegrationEnv does
// not list. test:integration calls it on the environment it is about to hand
// to `go test`: a variable added to the target and not to the list would be
// one the selection cannot see, and the untagged tests that wait for it would
// quietly stop running.
func CheckIntegrationEnv(envs map[string]string) error {
	known := IntegrationEnv()
	var unknown []string
	for name := range envs {
		if !slices.Contains(known, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("test:integration sets %s, which suitepatterns.IntegrationEnv does not list; "+
		"add it there so packages whose tests wait for it are selected", strings.Join(unknown, ", "))
}

// externalEnvReaders are packages outside the module that read a variable in
// IntegrationEnv themselves, so a test importing one depends on the target's
// environment without the variable's name appearing anywhere in this module.
var externalEnvReaders = []string{
	// Reads KUBEBUILDER_ASSETS to find etcd and kube-apiserver.
	"sigs.k8s.io/controller-runtime/pkg/envtest",
}

// Selection is the result of choosing the packages test:integration runs.
type Selection struct {
	// Why maps a selected package directory, relative to the module root, to
	// the reason it was selected.
	Why map[string]string
}

// Patterns returns the selection as `go test` package arguments, sorted.
func (s Selection) Patterns() []string {
	out := make([]string, 0, len(s.Why))
	for dir := range s.Why {
		out = append(out, "./"+dir)
	}
	sort.Strings(out)
	return out
}

// SelectIntegration chooses the packages test:integration runs: the ones that
// have something to run there that test:unit does not already run.
//
// A package is selected for either of two reasons.
//
// It holds a test file compiled only under the integration tag. That file is
// invisible to test:unit.
//
// Or its tests depend on the environment the target provides. An untagged test
// that starts a database when AP_TEST_POSTGRES is set, and skips when it is
// not, is compiled by test:unit and does nothing there. A package counts as
// depending on the environment when one of its test files, or any package of
// this module its tests import directly or indirectly, names a variable in
// IntegrationEnv or imports a package in externalEnvReaders. This is
// deliberately generous: a comment that mentions a variable selects the
// package, which costs a little time and loses nothing.
//
// Every other package's tests are untagged and never look at that environment,
// so running them again under the tag repeats test:unit and nothing more.
//
// An empty selection is an error. A scan that found nothing must not turn into
// a `go test` run over no packages that reports success.
func SelectIntegration(m *Module) (Selection, error) {
	sel := Selection{Why: map[string]string{}}
	reads := envReaders(m)
	for dir, files := range m.Dirs {
		for _, f := range files {
			if !f.Test || !f.CompiledUnder(integrationTags) {
				continue
			}
			if f.OnlyUnder(integrationTags) {
				sel.Why[dir] = f.Path + " is compiled only under the integration tag"
				break
			}
			if why := fileReadsEnv(m, f, dir, reads); why != "" {
				sel.Why[dir] = why
				// Keep looking: a tag-only file is the stronger reason.
			}
		}
	}
	if len(sel.Why) == 0 {
		return Selection{}, errors.New("no package was selected for test:integration; " +
			"the module scan found no integration test, which means it did not read the module")
	}
	return sel, nil
}

// fileReadsEnv says why a test file in dir depends on the integration
// environment, or returns "" when it does not.
func fileReadsEnv(m *Module, f File, dir string, reads map[string]string) string {
	if len(f.ReadsEnv) > 0 {
		return f.Path + " names " + strings.Join(f.ReadsEnv, ", ")
	}
	// A test file in package p is built together with p's own files, so p
	// counts as one of its imports whether or not it is written down.
	for _, imp := range append([]string{m.ImportPath + "/" + dir}, f.Imports...) {
		if why := importReadsEnv(m, imp, reads); why != "" {
			return fmt.Sprintf("%s depends on %s", f.Path, why)
		}
	}
	return ""
}

func importReadsEnv(m *Module, imp string, reads map[string]string) string {
	for _, ext := range externalEnvReaders {
		if imp == ext {
			return ext + ", which reads " + EnvtestAssets
		}
	}
	if dir, ok := m.dirOf(imp); ok {
		return reads[dir]
	}
	return ""
}

// dirOf maps an import path of this module to its directory.
func (m *Module) dirOf(imp string) (string, bool) {
	if imp == m.ImportPath {
		return ".", true
	}
	return strings.CutPrefix(imp, m.ImportPath+"/")
}

// envReaders maps each package directory whose non-test code depends on the
// integration environment, directly or through its imports, to a description
// of the file that does.
func envReaders(m *Module) map[string]string {
	reads := map[string]string{}
	visiting := map[string]bool{}
	var visit func(dir string) string
	visit = func(dir string) string {
		if why, done := reads[dir]; done {
			return why
		}
		if visiting[dir] {
			// Go forbids import cycles among non-test files, so this is
			// unreachable in a module that builds; do not recurse forever in
			// one that does not.
			return ""
		}
		visiting[dir] = true
		why := ""
		for _, f := range m.Dirs[dir] {
			if f.Test || !f.CompiledUnder(integrationTags) {
				continue
			}
			if len(f.ReadsEnv) > 0 {
				why = f.Path + ", which names " + strings.Join(f.ReadsEnv, ", ")
				break
			}
			for _, imp := range f.Imports {
				for _, ext := range externalEnvReaders {
					if imp == ext {
						why = f.Path + ", which imports " + ext
					}
				}
				if sub, ok := m.dirOf(imp); ok && why == "" {
					why = visit(sub)
				}
				if why != "" {
					break
				}
			}
			if why != "" {
				break
			}
		}
		visiting[dir] = false
		reads[dir] = why
		return why
	}
	for dir := range m.Dirs {
		visit(dir)
	}
	return reads
}
