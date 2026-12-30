package coverage

import (
	"strings"
	"testing"
)

const (
	baseSHA = "1111111111111111111111111111111111111111"
	headSHA = "2222222222222222222222222222222222222222"
)

// comparablePair returns a base report measured at the exact base revision and
// a PR report that names that revision as its base, under one measurement.
func comparablePair(baseFunctional, currentFunctional Metric) (base, current Report) {
	base = Report{
		SchemaVersion: "v1", AnalyzerVersion: AnalyzerVersion, PolicyHash: "same", Raw: baseFunctional, Functional: baseFunctional,
		Measurement: &Measurement{Scope: "./...", Instrumentation: "go-cover-v1", Toolchain: "go1.26.6", Definition: `{"hash":"sha256:same"}`, HeadSHA: baseSHA, TestedSHA: baseSHA},
	}
	current = base
	current.Raw, current.Functional = currentFunctional, currentFunctional
	current.Measurement = &Measurement{Scope: "./...", Instrumentation: "go-cover-v1", Toolchain: "go1.26.6", Definition: `{"hash":"sha256:same"}`, HeadSHA: headSHA, TestedSHA: "3333333333333333333333333333333333333333", BaseSHA: baseSHA}
	return base, current
}

func TestCompareRefusesIncompatibleMeasurement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(base, current *Report)
		reason string
	}{
		{"current measurement missing", func(_, c *Report) { c.Measurement = nil }, "measurement"},
		{"base measurement missing", func(b, _ *Report) { b.Measurement = nil }, "measurement"},
		{"scope differs", func(b, _ *Report) { b.Measurement.Scope = "./pkg/..." }, "scope"},
		{"scope unrecorded", func(b, c *Report) { b.Measurement.Scope, c.Measurement.Scope = "", "" }, "scope"},
		{"toolchain differs", func(b, _ *Report) { b.Measurement.Toolchain = "go1.25.0" }, "toolchain"},
		{"toolchain unrecorded", func(b, c *Report) { b.Measurement.Toolchain, c.Measurement.Toolchain = "", "" }, "toolchain"},
		{"instrumentation differs", func(b, _ *Report) { b.Measurement.Instrumentation = "go-cover-v2" }, "instrumentation"},
		{"measurement definition differs", func(b, _ *Report) { b.Measurement.Definition = `{"hash":"sha256:other"}` }, "measurement definition differs"},
		{"base measured at another revision", func(b, _ *Report) { b.Measurement.HeadSHA, b.Measurement.TestedSHA = headSHA, headSHA }, "base revision"},
		{"base is another PR's merge checkout of the expected base", func(b, _ *Report) { b.Measurement.HeadSHA = headSHA }, "stacked pull request has no baseline"},
		{"current names no base revision", func(_, c *Report) { c.Measurement.BaseSHA = "" }, "base revision"},
	} {
		t.Run(tc.name+": incompatible, no delta", func(t *testing.T) {
			base, current := comparablePair(metric(9, 10), metric(8, 10))
			tc.mutate(&base, &current)
			got, err := Compare(current, &base, "functional", 5)
			if err != nil {
				t.Fatal(err)
			}
			if got.Compatible || got.Regression || got.DropPP != nil {
				t.Fatalf("incompatible baseline compared: %+v", got)
			}
			if !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("reason %q does not name %q", got.Reason, tc.reason)
			}
		})
	}
}

func TestCompareAcceptsBaseTestedWithoutSeparateHead(t *testing.T) {
	base, current := comparablePair(metric(9, 10), metric(9, 10))
	base.Measurement.TestedSHA = ""
	got, err := Compare(current, &base, "functional", 5)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Compatible {
		t.Fatalf("exact base measurement refused: %+v", got)
	}
}

func TestCompareRefusesFunctionalWhileReportsWarn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(base, current *Report)
		metric     string
		compatible bool
	}{
		{"current warns, functional: refused", func(_, c *Report) { c.Warnings = []string{"unmatched guard"} }, "functional", false},
		{"base warns, functional: refused", func(b, _ *Report) { b.Warnings = []string{"unmatched guard"} }, "functional", false},
		{"current warns, raw: compared", func(_, c *Report) { c.Warnings = []string{"unmatched guard"} }, "raw", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, current := comparablePair(metric(9, 10), metric(8, 10))
			tc.mutate(&base, &current)
			got, err := Compare(current, &base, tc.metric, 5)
			if err != nil {
				t.Fatal(err)
			}
			if got.Compatible != tc.compatible {
				t.Fatalf("compatible=%v, want %v: %+v", got.Compatible, tc.compatible, got)
			}
			if !tc.compatible && (got.Regression || got.DropPP != nil || !strings.Contains(got.Reason, "warnings")) {
				t.Fatalf("refusal should carry no delta and name the warnings: %+v", got)
			}
		})
	}
}
