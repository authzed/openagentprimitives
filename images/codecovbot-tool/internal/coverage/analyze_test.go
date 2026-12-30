package coverage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pureReturnPolicy() Policy {
	p := DefaultPolicy()
	p.ExcludePureErrorReturns = true
	p.Text = "Exclude only pure error-propagation returns."
	return p
}

func fixture(t *testing.T, source string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module synthetic.test/unit\n\ngo 1.26\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unit.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}
func TestUnionAndPureErrorReturn(t *testing.T) {
	dir := fixture(t, "package unit\nfunc f(err error) error {\n if err != nil {\n  return err\n }\n return nil\n}\n")
	profile := "mode: atomic\nsynthetic.test/unit/unit.go:2.25,3.16 1 1\nsynthetic.test/unit/unit.go:3.16,5.3 1 0\nsynthetic.test/unit/unit.go:6.2,6.12 1 0\nmode: atomic\nsynthetic.test/unit/unit.go:2.25,3.16 1 0\n"
	got, err := Analyze(strings.NewReader(profile), dir, pureReturnPolicy(), Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Raw.Covered != 1 || got.Raw.Total != 3 || got.Functional.Covered != 1 || got.Functional.Total != 2 || len(got.Exclusions) != 1 {
		t.Fatalf("unexpected report: %+v", got)
	}
}

func TestPureRulesAndMeaningfulWork(t *testing.T) {
	for _, tc := range []struct {
		body    string
		exclude bool
	}{
		{"return err", true}, {"return nil, err", true}, {"return 0, false, \"\", err", true},
		{"return wrap(err)", false}, {"log(err); return err", false}, {"cleanup(); return err", false},
		{"return cached, err", false}, {"return 1, err", false}, {"return nil", false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			src := "package unit\nfunc f(err error) {\n if err != nil { " + tc.body + " }\n}\n"
			dir := fixture(t, src)
			// The whole guard body is one instrumented block, including its braces.
			line := strings.Split(src, "\n")[2]
			profile := fmt.Sprintf("mode: set\nunit.go:3.16,3.%d 1 0\n", len(line)+1)
			got, err := Analyze(strings.NewReader(profile), dir, pureReturnPolicy(), Manifest{})
			if err != nil {
				t.Fatal(err)
			}
			if (len(got.Exclusions) == 1) != tc.exclude {
				t.Fatalf("exclusions=%+v", got.Exclusions)
			}
		})
	}
}
func TestRejectMalformedProfiles(t *testing.T) {
	dir := fixture(t, "package unit\nfunc f() {}\n")
	for _, profile := range []string{
		"mode: nope\n", "mode: set\n../unit.go:2.1,2.5 1 0\n", "mode: set\nabsent.go:2.1,2.5 1 0\n",
		"mode: set\nunit.go:2.1,2.500 1 0\n", "mode: set\nunit.go:2.1,2.5 1 -1\n",
		"mode: set\nunit.go:2.1,2.5 1 0\nunit.go:2.1,2.5 2 0\n", "mode: set\nmode: count\n",
	} {
		if _, err := Analyze(strings.NewReader(profile), dir, pureReturnPolicy(), Manifest{}); err == nil {
			t.Errorf("accepted %q", profile)
		}
	}
}
func TestExplicitExclusionAndStaleDigest(t *testing.T) {
	src := "package unit\nfunc f() {}\n"
	dir := fixture(t, src)
	e := Exclusion{File: "unit.go", SourceDigest: digest([]byte(src)), StartLine: 2, StartColumn: 1, EndLine: 2, EndColumn: 12, Statements: 1, Reason: "reviewed policy"}
	p := "mode: count\nunit.go:2.1,2.12 1 8\n"
	m := Manifest{SchemaVersion: "v1", Exclusions: []Exclusion{e}}
	got, err := Analyze(strings.NewReader(p), dir, pureReturnPolicy(), m)
	if err != nil {
		t.Fatal(err)
	}
	if got.Functional.Total != 0 || got.Functional.Percent != nil || got.Excluded.Covered != 1 {
		t.Fatalf("unexpected %+v", got)
	}
	m.Exclusions[0].SourceDigest = "sha256:stale"
	if _, err := Analyze(strings.NewReader(p), dir, pureReturnPolicy(), m); err == nil {
		t.Fatal("accepted stale source")
	}
}
func TestComparisonAndPolicyIdentity(t *testing.T) {
	base, current := comparablePair(metric(9, 10), metric(8, 10))
	got, err := Compare(current, &base, "functional", 5)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Compatible || !got.Regression || got.DropPP == nil || *got.DropPP != 10 {
		t.Fatalf("%+v", got)
	}
	current.PolicyHash = "changed"
	got, err = Compare(current, &base, "functional", 5)
	if err != nil {
		t.Fatal(err)
	}
	if got.Compatible || got.Regression || got.DropPP != nil {
		t.Fatalf("incompatible baseline compared: %+v", got)
	}
}
func TestClassPolicyCanExcludeWholeMultiStatementBlock(t *testing.T) {
	src := "package unit\nfunc f() { println(1); println(2) }\n"
	dir := fixture(t, src)
	e := Exclusion{File: "unit.go", SourceDigest: digest([]byte(src)), StartLine: 2, StartColumn: 10, EndLine: 2, EndColumn: 34, Statements: 2, Reason: "Class policy excludes all diagnostic output in this block"}
	policy := Policy{SchemaVersion: "v1", Text: "Exclude diagnostic output; retain all other statements."}
	got, err := Analyze(strings.NewReader("mode: set\nunit.go:2.10,2.34 2 0\n"), dir, policy, Manifest{SchemaVersion: "v1", Exclusions: []Exclusion{e}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Raw.Total != 2 || got.Functional.Total != 0 || got.Excluded.Total != 2 || got.Policy.Text != policy.Text {
		t.Fatalf("class policy not applied: %+v", got)
	}
	retained, err := Analyze(strings.NewReader("mode: set\nunit.go:2.10,2.34 2 0\n"), dir, Policy{SchemaVersion: "v1", Text: "Retain every statement."}, Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if retained.Raw.Total != got.Raw.Total || retained.Functional.Total != 2 || retained.PolicyHash == got.PolicyHash {
		t.Fatalf("different class definitions were conflated: %+v %+v", retained, got)
	}
	e.Statements = 1
	if _, err := Analyze(strings.NewReader("mode: set\nunit.go:2.10,2.34 2 0\n"), dir, policy, Manifest{SchemaVersion: "v1", Exclusions: []Exclusion{e}}); err == nil {
		t.Fatal("accepted partial block exclusion")
	}
}

func TestDefaultPolicyRetainsAllStatements(t *testing.T) {
	dir := fixture(t, "package unit\nfunc f(err error) error {\n if err != nil { return err }\n return nil\n}\n")
	got, err := Analyze(strings.NewReader("mode: count\nunit.go:3.16,3.30 1 0\n"), dir, DefaultPolicy(), Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Exclusions) != 0 || got.Functional.Total != got.Raw.Total {
		t.Fatalf("tool imposed its own functional definition: %+v", got)
	}
}

func TestCoveredAndUncoveredPolicyIdentical(t *testing.T) {
	dir := fixture(t, "package unit\nfunc f(err error) error {\n if err != nil { return err }\n return nil\n}\n")
	a, err := Analyze(strings.NewReader("mode: count\nunit.go:3.16,3.30 1 0\n"), dir, pureReturnPolicy(), Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Analyze(strings.NewReader("mode: count\nunit.go:3.16,3.30 1 7\n"), dir, pureReturnPolicy(), Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Exclusions) != 1 || len(b.Exclusions) != 1 || a.PolicyHash != b.PolicyHash || a.Excluded.Covered != 0 || b.Excluded.Covered != 1 || a.Functional.Total != 0 || b.Functional.Total != 0 {
		t.Fatalf("%+v %+v", a, b)
	}
}
func TestComparisonThresholdBoundary(t *testing.T) {
	b, c := comparablePair(metric(9, 10), metric(8, 10))
	got, err := Compare(c, &b, "functional", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Regression {
		t.Fatal("positive drop equal to threshold should regress")
	}
	c.Functional = b.Functional
	got, err = Compare(c, &b, "functional", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Regression {
		t.Fatal("no drop is not a regression")
	}
}
func TestRejectConflictingBlockExtents(t *testing.T) {
	dir := fixture(t, "package unit\nfunc f() { println(1) }\n")
	_, err := Analyze(strings.NewReader("mode: count\nunit.go:2.10,2.23 1 1\nunit.go:2.10,2.22 1 1\n"), dir, pureReturnPolicy(), Manifest{})
	if err == nil {
		t.Fatal("conflicting block extents can double count the same statements")
	}
}

// go test -coverprofile emits a zero-width, zero-statement block for an empty
// case or default clause; this profile is verbatim from a real run.
func TestAcceptEmptyClauseBlocks(t *testing.T) {
	dir := fixture(t, "package unit\n\nfunc F(n int) int {\n\tswitch n {\n\tcase 1:\n\tcase 2:\n\t\treturn 2\n\tdefault:\n\t}\n\treturn 0\n}\n")
	profile := "mode: set\n" +
		"synthetic.test/unit/unit.go:3.19,4.11 1 1\n" +
		"synthetic.test/unit/unit.go:5.9,5.9 0 0\n" +
		"synthetic.test/unit/unit.go:6.9,7.11 1 1\n" +
		"synthetic.test/unit/unit.go:8.10,8.10 0 0\n" +
		"synthetic.test/unit/unit.go:10.2,10.10 1 0\n"
	got, err := Analyze(strings.NewReader(profile), dir, DefaultPolicy(), Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Raw.Covered != 2 || got.Raw.Total != 3 || got.Functional.Covered != 2 || got.Functional.Total != 3 {
		t.Fatalf("unexpected report: %+v", got)
	}
	if len(got.Blocks) != 3 {
		t.Fatalf("zero-statement blocks should not be listed: %+v", got.Blocks)
	}
}

func TestRejectZeroWidthBlockWithStatements(t *testing.T) {
	dir := fixture(t, "package unit\nfunc f() {}\n")
	if _, err := Analyze(strings.NewReader("mode: set\nsynthetic.test/unit/unit.go:2.5,2.5 1 0\n"), dir, DefaultPolicy(), Manifest{}); err == nil {
		t.Fatal("accepted a zero-width block that claims statements")
	}
}

func TestModuleDirectiveForms(t *testing.T) {
	for _, tc := range []struct{ name, gomod string }{
		{"plain", "module synthetic.test/unit\n"},
		{"trailing comment", "module synthetic.test/unit // the unit module\n"},
		{"quoted", "module \"synthetic.test/unit\"\n"},
		{"backquoted", "module `synthetic.test/unit`\n"},
		{"leading comment and indentation", "// header\n  module synthetic.test/unit\n\ngo 1.26\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fixture(t, "package unit\nfunc f() {\n\tprintln()\n}\n")
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(tc.gomod), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := Analyze(strings.NewReader("mode: set\nsynthetic.test/unit/unit.go:2.10,4.2 1 1\n"), dir, DefaultPolicy(), Manifest{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Raw.Covered != 1 || got.Raw.Total != 1 {
				t.Fatalf("unexpected report: %+v", got)
			}
		})
	}
}

// guardSource has a multi-line guard, a guard with a comment above its return,
// a one-line guard, and a guard with a trailing comment.
const guardSource = "package unit\n\nimport \"strconv\"\n\n" +
	"func A(s string) (int, error) {\n\tn, err := strconv.Atoi(s)\n\tif err != nil {\n\t\treturn 0, err\n\t}\n\treturn n, nil\n}\n\n" +
	"func B(s string) (int, error) {\n\tn, err := strconv.Atoi(s)\n\tif err != nil {\n\t\t// propagate\n\t\treturn 0, err\n\t}\n\treturn n, nil\n}\n\n" +
	"func C(s string) (int, error) {\n\tn, err := strconv.Atoi(s)\n\tif err != nil { return 0, err }\n\treturn n, nil\n}\n\n" +
	"func D(s string) error {\n\t_, err := strconv.Atoi(s)\n\tif err != nil {\n\t\treturn err // trailing\n\t}\n\treturn nil\n}\n"

// The profiles are verbatim `go test -coverprofile` output for guardSource
// (module path rewritten); they must stay literal because CI builds this tool
// with one toolchain.
const (
	guardProfileGo126 = "mode: set\n" +
		"synthetic.test/unit/unit.go:5.31,7.16 2 1\nsynthetic.test/unit/unit.go:7.16,9.3 1 0\nsynthetic.test/unit/unit.go:10.2,10.15 1 1\n" +
		"synthetic.test/unit/unit.go:13.31,15.16 2 1\nsynthetic.test/unit/unit.go:15.16,18.3 1 0\nsynthetic.test/unit/unit.go:19.2,19.15 1 1\n" +
		"synthetic.test/unit/unit.go:22.31,24.16 2 1\nsynthetic.test/unit/unit.go:24.16,24.33 1 0\nsynthetic.test/unit/unit.go:25.2,25.15 1 1\n" +
		"synthetic.test/unit/unit.go:28.24,30.16 2 1\nsynthetic.test/unit/unit.go:30.16,32.3 1 0\nsynthetic.test/unit/unit.go:33.2,33.12 1 1\n"
	guardProfileGo127 = "mode: set\n" +
		"synthetic.test/unit/unit.go:6.2,7.16 2 1\nsynthetic.test/unit/unit.go:8.3,9.1 1 0\nsynthetic.test/unit/unit.go:10.2,10.15 1 1\n" +
		"synthetic.test/unit/unit.go:14.2,15.16 2 1\nsynthetic.test/unit/unit.go:17.3,18.1 1 0\nsynthetic.test/unit/unit.go:19.2,19.15 1 1\n" +
		"synthetic.test/unit/unit.go:23.2,24.16 2 1\nsynthetic.test/unit/unit.go:24.18,24.33 1 0\nsynthetic.test/unit/unit.go:25.2,25.15 1 1\n" +
		"synthetic.test/unit/unit.go:29.2,30.16 2 1\nsynthetic.test/unit/unit.go:31.3,32.1 1 0\nsynthetic.test/unit/unit.go:33.2,33.12 1 1\n"
)

func TestPureErrorReturnAcrossToolchainBlockShapes(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		excluded      int
		warning       string
	}{
		{"go1.26 brace-to-brace bodies: all four excluded, no warning", guardProfileGo126, 4, ""},
		{"go1.27 return-to-brace-line bodies: all four excluded, no warning", guardProfileGo127, 4, ""},
		// A body block that ends before its return does: no toolchain emits
		// this, so the guard must be reported rather than silently retained.
		{"unrecognized body shape: guard retained, warning names it", strings.Replace(guardProfileGo127, "unit.go:8.3,9.1 1 0", "unit.go:8.3,8.10 1 0", 1), 3, "1 of 4 recognized error-return guards (first at unit.go:7)"},
		{"guard body absent from profile: warning names it", strings.Replace(guardProfileGo127, "synthetic.test/unit/unit.go:31.3,32.1 1 0\n", "", 1), 3, "1 of 4 recognized error-return guards (first at unit.go:30)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Analyze(strings.NewReader(tc.profile), fixture(t, guardSource), pureReturnPolicy(), Manifest{})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Exclusions) != tc.excluded {
				t.Fatalf("excluded %d guards, want %d: %+v", len(got.Exclusions), tc.excluded, got.Exclusions)
			}
			for _, e := range got.Exclusions {
				if e.Reason != "builtin:pure-error-propagation" || e.Statements != 1 {
					t.Fatalf("unexpected exclusion %+v", e)
				}
			}
			if got.Excluded.Total != int64(tc.excluded) || got.Functional.Total != got.Raw.Total-int64(tc.excluded) {
				t.Fatalf("functional does not drop the excluded guards: %+v", got)
			}
			switch {
			case tc.warning == "" && len(got.Warnings) != 0:
				t.Fatalf("unexpected warnings %q", got.Warnings)
			case tc.warning != "" && (len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], tc.warning)):
				t.Fatalf("warnings %q do not name %q", got.Warnings, tc.warning)
			}
		})
	}
}

func TestPureErrorReturnWarningsOnlyWhenRuleEnabled(t *testing.T) {
	profile := strings.Replace(guardProfileGo127, "unit.go:8.3,9.1 1 0", "unit.go:8.3,8.10 1 0", 1)
	got, err := Analyze(strings.NewReader(profile), fixture(t, guardSource), DefaultPolicy(), Manifest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 0 || len(got.Exclusions) != 0 {
		t.Fatalf("a disabled rule should neither exclude nor warn: %+v", got)
	}
}
