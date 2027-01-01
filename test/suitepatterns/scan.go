package suitepatterns

import (
	"bytes"
	"errors"
	"fmt"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// suiteTags are the build tags that select a suite. Every other tag in a
// constraint (an OS, an architecture, race) is about the machine, not about
// which suite runs the file.
var suiteTags = []string{"integration", "e2e"}

// File is one Go source file of the module, as far as suite selection cares.
type File struct {
	// Path is slash-separated and relative to the module root.
	Path string
	// Test reports a _test.go file.
	Test bool
	// Constraint is the file's //go:build expression, nil when it has none.
	Constraint constraint.Expr
	// Imports are the import paths the file names.
	Imports []string
	// ReadsEnv lists the names in IntegrationEnv that appear in the file.
	ReadsEnv []string
}

// CompiledUnder reports whether the file is compiled when a suite sets tags.
//
// Tags that do not select a suite are tried both ways, all present and all
// absent, and the file counts as compiled if either holds: `darwin && arm64`
// and `!linux` are both files some machine builds, and which machine is not
// the question here.
func (f File) CompiledUnder(tags []string) bool {
	if f.Constraint == nil {
		return true
	}
	for _, others := range []bool{true, false} {
		if f.Constraint.Eval(func(tag string) bool {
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

// OnlyUnder reports whether the file is compiled under tags and not without
// them: a file `go test` with no tags never sees.
func (f File) OnlyUnder(tags []string) bool {
	return f.CompiledUnder(tags) && !f.CompiledUnder(nil)
}

// Module is every Go file of the module, grouped by package directory.
type Module struct {
	// ImportPath is the module path from go.mod.
	ImportPath string
	// Dirs maps a slash-separated directory relative to the module root to
	// the Go files in it.
	Dirs map[string][]File
}

// Scan reads every Go file under root, the directory holding go.mod.
//
// It walks from the module root rather than from a list of known directories,
// because a scan pointed at the roots someone remembered is the mistake this
// package exists to prevent. It skips what the go tool skips: names starting
// with "." or "_", testdata, vendor, and any directory that is its own module.
// node_modules is skipped for speed; it holds no Go the module builds.
func Scan(root string) (*Module, error) {
	modPath, err := modulePath(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	m := &Module{ImportPath: modPath, Dirs: map[string][]File{}}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && skipDir(p, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		f, err := readFile(p, filepath.ToSlash(rel))
		if err != nil {
			// A file this scan cannot read is a file whose build tags and
			// imports are unknown, which is not the same as a file with none.
			return fmt.Errorf("%s: %w", rel, err)
		}
		dir := path.Dir(f.Path)
		m.Dirs[dir] = append(m.Dirs[dir], f)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// TestFiles returns every _test.go file of the module, sorted by path.
func (m *Module) TestFiles() []File {
	var out []File
	for _, files := range m.Dirs {
		for _, f := range files {
			if f.Test {
				out = append(out, f)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func readFile(abs, rel string) (File, error) {
	src, err := os.ReadFile(abs)
	if err != nil {
		return File{}, err
	}
	f := File{Path: rel, Test: strings.HasSuffix(rel, "_test.go")}
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if constraint.IsGoBuild(line) {
			if f.Constraint, err = constraint.Parse(line); err != nil {
				return File{}, err
			}
			break
		}
		// A constraint has to precede the package clause.
		if strings.HasPrefix(line, "package ") {
			break
		}
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), abs, src, parser.ImportsOnly)
	if err != nil {
		return File{}, err
	}
	for _, imp := range parsed.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return File{}, err
		}
		f.Imports = append(f.Imports, p)
	}
	for _, name := range IntegrationEnv() {
		if bytes.Contains(src, []byte(name)) {
			f.ReadsEnv = append(f.ReadsEnv, name)
		}
	}
	return f, nil
}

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

func modulePath(goMod string) (string, error) {
	src, err := os.ReadFile(goMod)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(src), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", errors.New(goMod + ": no module line")
}

// ModuleRoot walks up from dir to the directory holding go.mod.
func ModuleRoot(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod at or above the starting directory")
		}
		dir = parent
	}
}
