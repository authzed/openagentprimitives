package suitepatterns

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMageRunFiltersMatchATest fails when a mage target passes `go test` a
// -run or -fuzz filter that no test function in its packages matches.
//
// `go test -run Name ./pkg` exits 0 when nothing is called Name. test:e2e ran
// ./cmd/oap/ that way, filtered to a prefix no test had, and reported success
// for a step that executed nothing.
func TestMageRunFiltersMatchATest(t *testing.T) {
	root, m := scanModule(t)
	filters, problems := mageRunFilters(t, filepath.Join(root, "magefiles"))
	require.NotEmpty(t, filters, "found no -run or -fuzz filter in magefiles/; the scan is not reading it")
	for _, f := range filters {
		problems = append(problems, f.check(root, m)...)
	}
	sort.Strings(problems)
	assert.Empty(t, problems, "a filter that matches nothing makes `go test` pass without running a test")
}

// TestRunFilterCheck pins the filter check over a throwaway module.
func TestRunFilterCheck(t *testing.T) {
	root := writeModule(t, map[string]string{
		"a/a_test.go":       "package a\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n\nfunc FuzzParse(f *testing.F) {}\n\nfunc helper() {}\n",
		"a/tagged_test.go":  "//go:build e2e\n\npackage a\n\nimport \"testing\"\n\nfunc TestTagged(t *testing.T) {}\n",
		"a/sub/sub_test.go": "package sub\n\nimport \"testing\"\n\nfunc TestBelow(t *testing.T) {}\n",
		"empty/e.go":        "package empty\n",
	})
	m, err := Scan(root)
	require.NoError(t, err)

	cases := []struct {
		name    string
		filter  runFilter
		problem string
	}{
		{name: "run filter naming a test: ok", filter: runFilter{run: "TestAlpha", patterns: []string{"./a/"}}},
		{name: "run filter naming a subtest of a test: ok", filter: runFilter{run: "TestAlpha/case", patterns: []string{"./a"}}},
		{name: "run filter naming no test: reported", filter: runFilter{run: "TestGone", patterns: []string{"./a"}}, problem: `-run "TestGone" matches no test`},
		{name: "run filter naming a helper that is not a test: reported", filter: runFilter{run: "helper", patterns: []string{"./a"}}, problem: "matches no test"},
		{name: "run filter naming a test only a build tag compiles, tag not set: reported", filter: runFilter{run: "TestTagged", patterns: []string{"./a"}}, problem: "matches no test"},
		{name: "run filter naming a test only a build tag compiles, tag set: ok", filter: runFilter{run: "TestTagged", tags: []string{"e2e"}, patterns: []string{"./a"}}},
		{name: "run filter naming a test in a package below a single-package pattern: reported", filter: runFilter{run: "TestBelow", patterns: []string{"./a"}}, problem: "matches no test"},
		{name: "run filter naming a test below a tree pattern: ok", filter: runFilter{run: "TestBelow", patterns: []string{"./a/..."}}},
		{name: "fuzz filter naming a fuzz target, tests switched off: ok", filter: runFilter{run: "^$", fuzz: "FuzzParse", patterns: []string{"./a"}}},
		{name: "fuzz filter naming no fuzz target: reported", filter: runFilter{run: "^$", fuzz: "FuzzGone", patterns: []string{"./a"}}, problem: `-fuzz "FuzzGone" matches no fuzz target`},
		{name: "run filter that matches nothing with no fuzz filter: reported", filter: runFilter{run: "^$", patterns: []string{"./a"}}, problem: "matches no test"},
		{name: "filter with no package it can be read against: reported", filter: runFilter{run: "TestAlpha"}, problem: "no package pattern"},
		{name: "filter over a pattern with no test files: reported", filter: runFilter{run: "TestAlpha", patterns: []string{"./empty"}}, problem: "matches no test"},
		{name: "filter that is not a regular expression: reported", filter: runFilter{run: "Test(", patterns: []string{"./a"}}, problem: "not a regular expression"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.filter.where = "fixture"
			got := strings.Join(tc.filter.check(root, m), "\n")
			if tc.problem == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.problem)
		})
	}
}

// TestMageRunFilters pins how filters are read out of mage source, including
// the shapes the scan refuses to guess at.
func TestMageRunFilters(t *testing.T) {
	const header = "//go:build mage\n\npackage main\n\n"
	cases := []struct {
		name    string
		body    string
		want    []runFilter
		problem string
	}{
		{
			name: "separate -run argument in a call: read with its tags and packages",
			body: `func a() { run("go", "test", "-tags=e2e", "-run", "TestX", "./cmd/oap/") }`,
			want: []runFilter{{run: "TestX", tags: []string{"e2e"}, patterns: []string{"./cmd/oap/"}}},
		},
		{
			name: "-run= and -fuzz= in a slice literal: read together",
			body: `var args = []string{"test", "-run=^$", "-fuzz=FuzzX", "./pkg/p/..."}`,
			want: []runFilter{{run: "^$", fuzz: "FuzzX", patterns: []string{"./pkg/p/..."}}},
		},
		{
			name: "no filter: nothing read",
			body: `func a() { run("go", "test", "-count=1", "./pkg/...") }`,
		},
		{
			name:    "-run whose value is not a string literal: reported",
			body:    `func a(name string) { run("go", "test", "-run", name, "./cmd/oap/") }`,
			problem: "not a string literal",
		},
		{
			name:    "-run built by concatenation: reported",
			body:    `func a(name string) { run("go", "test", "-run="+name, "./cmd/oap/") }`,
			problem: "cannot be read",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "magefile.go"), []byte(header+tc.body+"\n"), 0o644))
			got, problems := mageRunFilters(t, dir)
			for i := range got {
				got[i].where = ""
			}
			if tc.problem != "" {
				assert.Contains(t, strings.Join(problems, "\n"), tc.problem)
				return
			}
			assert.Empty(t, problems)
			assert.Equal(t, tc.want, got)
		})
	}
}

// runFilter is one `go test` invocation in mage source that narrows what runs
// by name.
type runFilter struct {
	where    string
	run      string
	fuzz     string
	tags     []string
	patterns []string
}

// check returns what is wrong with the filter, if anything: every name filter
// has to match a function in the packages the invocation names.
func (f runFilter) check(root string, m *Module) []string {
	if len(f.patterns) == 0 {
		return []string{f.where + ": a filtered go test has no package pattern written beside it, so the filter cannot be checked"}
	}
	var tests, fuzzes []string
	for dir, files := range m.Dirs {
		if !Covers(f.patterns, dir) {
			continue
		}
		for _, file := range files {
			if !file.Test || !file.CompiledUnder(f.tags) {
				continue
			}
			names, err := testFuncs(filepath.Join(root, filepath.FromSlash(file.Path)))
			if err != nil {
				return []string{fmt.Sprintf("%s: %v", f.where, err)}
			}
			for _, n := range names {
				if strings.HasPrefix(n, "Fuzz") {
					fuzzes = append(fuzzes, n)
				}
				tests = append(tests, n)
			}
		}
	}
	over := strings.Join(f.patterns, " ")
	var problems []string
	matches := func(flag, expr string, names []string) (bool, bool) {
		// -run matches each slash-separated element against one level of the
		// test's name; only the first names a function.
		re, err := regexp.Compile(strings.SplitN(expr, "/", 2)[0])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %s %q is not a regular expression: %v", f.where, flag, expr, err))
			return false, false
		}
		for _, n := range names {
			if re.MatchString(n) {
				return true, true
			}
		}
		return false, true
	}
	if f.fuzz != "" {
		if ok, valid := matches("-fuzz", f.fuzz, fuzzes); valid && !ok {
			problems = append(problems, fmt.Sprintf("%s: -fuzz %q matches no fuzz target in %s", f.where, f.fuzz, over))
		}
	}
	// `-run=^$` beside -fuzz is how a fuzz run switches the tests off, and is
	// the one filter that is meant to match nothing.
	if f.run != "" && !(f.fuzz != "" && f.run == "^$") {
		if ok, valid := matches("-run", f.run, tests); valid && !ok {
			problems = append(problems, fmt.Sprintf("%s: -run %q matches no test in %s", f.where, f.run, over))
		}
	}
	return problems
}

// testFuncs returns the names of the functions in a test file that `go test`
// would run by name.
func testFuncs(file string) ([]string, error) {
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		for _, prefix := range []string{"Test", "Fuzz", "Benchmark", "Example"} {
			if strings.HasPrefix(fn.Name.Name, prefix) {
				names = append(names, fn.Name.Name)
				break
			}
		}
	}
	return names, nil
}

// mageRunFilters reads every -run and -fuzz filter out of the Go files in dir.
//
// A filter is read from the argument list it is written in: the arguments of a
// call, or the elements of a slice literal. Its tags and package patterns are
// the string literals beside it. Anything it cannot read that way — a filter
// whose value is a variable, or one built by concatenation — comes back as a
// problem, because a filter this test cannot see is one it cannot vouch for.
func mageRunFilters(t *testing.T, dir string) (filters []runFilter, problems []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		require.NoError(t, err)

		read := map[token.Pos]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			var list []ast.Expr
			switch n := n.(type) {
			case *ast.CallExpr:
				list = n.Args
			case *ast.CompositeLit:
				list = n.Elts
			default:
				return true
			}
			f := runFilter{}
			found := false
			for i, arg := range list {
				s, ok := stringLit(arg)
				if !ok {
					continue
				}
				switch {
				case s == "-run" || s == "-fuzz":
					read[arg.Pos()] = true
					found = true
					value, ok := "", false
					if i+1 < len(list) {
						value, ok = stringLit(list[i+1])
					}
					if !ok {
						problems = append(problems, fmt.Sprintf("%s: the value of %s is not a string literal, so it cannot be checked",
							fset.Position(arg.Pos()), s))
						continue
					}
					if s == "-run" {
						f.run = value
					} else {
						f.fuzz = value
					}
				case strings.HasPrefix(s, "-run="):
					read[arg.Pos()] = true
					found = true
					f.run = strings.TrimPrefix(s, "-run=")
				case strings.HasPrefix(s, "-fuzz="):
					read[arg.Pos()] = true
					found = true
					f.fuzz = strings.TrimPrefix(s, "-fuzz=")
				case strings.HasPrefix(s, "-tags="):
					f.tags = strings.Split(strings.TrimPrefix(s, "-tags="), ",")
				case strings.HasPrefix(s, "./"):
					f.patterns = append(f.patterns, s)
				}
			}
			if found {
				f.where = path.Base(dir) + "/" + e.Name() + ":" + strconv.Itoa(fset.Position(n.Pos()).Line)
				filters = append(filters, f)
			}
			return true
		})
		// Any other place a filter flag is written is one the pass above did
		// not understand.
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || read[lit.Pos()] {
				return true
			}
			s, ok := stringLit(lit)
			if !ok {
				return true
			}
			for _, flag := range []string{"-run", "-fuzz"} {
				if s == flag || strings.HasPrefix(s, flag+"=") {
					problems = append(problems, fmt.Sprintf("%s: %q is written where its value and packages cannot be read; "+
						"pass it as a string literal in the go test argument list", fset.Position(lit.Pos()), s))
				}
			}
			return true
		})
	}
	return filters, problems
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}
