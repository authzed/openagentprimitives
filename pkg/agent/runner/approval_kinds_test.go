package runner

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
)

// askKindsPublishedElsewhere are kinds raised outside the runner's pipeline and
// published by another host: authzd's pipelinehost (pkg/authz/authzd/
// pipelinehost) owns the metaagent's cold_start and metaagent_scope asks.
var askKindsPublishedElsewhere = map[string]string{
	"cold_start":      "authzd pipelinehost",
	"metaagent_scope": "authzd pipelinehost",
}

// TestEveryRaisedApprovalKindIsRegistered scans the module's non-test source
// for every pipeline.ApprovalAsk kind a hook can raise — a Kind field in an
// ApprovalAsk literal, or an assignment to an ask's .Kind — resolving string
// constants across packages, and requires each to have a registered
// approvalKind. A new kind therefore cannot be added without one: the host
// would refuse to publish it, and this test says so first.
func TestEveryRaisedApprovalKindIsRegistered(t *testing.T) {
	root := moduleRoot(t)
	consts := map[string]ast.Expr{} // "pkgname.Const" -> value expression
	type use struct {
		pkg  string
		expr ast.Expr
		at   string
	}
	var uses []use
	fset := token.NewFileSet()
	for _, dir := range []string{"pkg", "internal", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				return perr
			}
			pkg := f.Name.Name
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.ValueSpec:
					for i, name := range x.Names {
						if i < len(x.Values) {
							consts[pkg+"."+name.Name] = x.Values[i]
						}
					}
				case *ast.CompositeLit:
					if !isApprovalAskType(x.Type) {
						return true
					}
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Kind" {
								uses = append(uses, use{pkg, kv.Value, fset.Position(kv.Pos()).String()})
							}
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range x.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "Kind" || i >= len(x.Rhs) {
							continue
						}
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "ask" {
							uses = append(uses, use{pkg, x.Rhs[i], fset.Position(x.Pos()).String()})
						}
					}
				}
				return true
			})
			return nil
		}))
	}
	require.NotEmpty(t, uses, "the scan must find the kinds hooks raise")

	var resolve func(pkg string, e ast.Expr, depth int) (string, bool)
	resolve = func(pkg string, e ast.Expr, depth int) (string, bool) {
		if depth > 8 {
			return "", false
		}
		switch v := e.(type) {
		case *ast.BasicLit:
			s, err := strconv.Unquote(v.Value)
			return s, err == nil
		case *ast.Ident:
			if c, ok := consts[pkg+"."+v.Name]; ok {
				return resolve(pkg, c, depth+1)
			}
		case *ast.SelectorExpr:
			if id, ok := v.X.(*ast.Ident); ok {
				if c, ok := consts[id.Name+"."+v.Sel.Name]; ok {
					return resolve(id.Name, c, depth+1)
				}
			}
		}
		return "", false
	}

	raised := map[string]bool{}
	for _, u := range uses {
		kind, ok := resolve(u.pkg, u.expr, 0)
		if !ok {
			// A kind computed at run time (a variable) is not something this
			// scan can name; the kinds it carries are raised literally
			// elsewhere and checked there.
			continue
		}
		raised[kind] = true
	}
	var missing []string
	for kind := range raised {
		if _, elsewhere := askKindsPublishedElsewhere[kind]; elsewhere {
			continue
		}
		if _, ok := approvalKindFor(kind); !ok {
			missing = append(missing, kind)
		}
	}
	sort.Strings(missing)
	assert.Empty(t, missing, "approval kinds raised with no registered approvalKind (approval_kinds.go)")
	for _, want := range []string{"tool_call", "leakage_share", "content_inspection", "plan_phase", "plan_amendment",
		"precondition_waiver", "preference_save", "login_human_step", "browser_action"} {
		assert.True(t, raised[want], "the scan should have found %q being raised", want)
	}
}

func TestApprovalKindRegistry(t *testing.T) {
	kinds := registeredApprovalKinds()
	sort.Strings(kinds)
	assert.Equal(t, []string{"browser_action", "content_inspection", "leakage_share", "login_human_step",
		"plan_amendment", "plan_phase", "precondition_waiver", "preference_save", "tool_call"}, kinds)
	_, ok := approvalKindFor("no_such_kind")
	assert.False(t, ok, "an unknown kind has no handler; the host refuses to publish it")
	assert.Panics(t, func() { registerApprovalKind("tool_call", toolCallApproval{}) }, "a kind registers once")
	assert.Panics(t, func() { registerApprovalKind("", toolCallApproval{}) })
}

func isApprovalAskType(e ast.Expr) bool {
	switch t := e.(type) {
	case *ast.SelectorExpr:
		return t.Sel.Name == "ApprovalAsk"
	case *ast.Ident:
		return t.Name == "ApprovalAsk"
	}
	return false
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	require.NoError(t, err)
	for {
		if _, err := fs.Stat(osDirFS(dir), "go.mod"); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "no go.mod above the test")
		dir = parent
	}
}

func osDirFS(dir string) fs.FS { return os.DirFS(dir) }

// TestNoApproversPolicyFor pins which approval kinds end the session when
// nobody can decide them and which refuse only the one call. Only a browser
// action refuses; every other kind keeps the fail-closed halt.
func TestNoApproversPolicyFor(t *testing.T) {
	for _, kind := range registeredApprovalKinds() {
		want := pipeline.NoApproversHalt
		if kind == categories.BrowserAction {
			want = pipeline.NoApproversDeny
		}
		assert.Equal(t, want, noApproversPolicyFor(kind), "approval kind %q", kind)
	}
	assert.Equal(t, pipeline.NoApproversHalt, noApproversPolicyFor("not-registered"), "an unknown kind halts")
}
