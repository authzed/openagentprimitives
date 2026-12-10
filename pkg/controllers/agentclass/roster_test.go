package agentclass

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestValidateRoster(t *testing.T) {
	cases := []struct {
		name     string
		root     string
		rosters  map[string][]string
		maxDepth int
		wantErr  string
	}{
		{
			name:     "no roster: valid",
			root:     "demo-solo",
			rosters:  map[string][]string{"demo-solo": nil},
			maxDepth: 3,
		},
		{
			name:     "flat roster: valid",
			root:     "demo-lead",
			rosters:  map[string][]string{"demo-lead": {"demo-coder"}, "demo-coder": nil},
			maxDepth: 3,
		},
		{
			name:     "direct cycle",
			root:     "demo-lead",
			rosters:  map[string][]string{"demo-lead": {"demo-coder"}, "demo-coder": {"demo-lead"}},
			maxDepth: 3,
			wantErr:  "delegation cycle",
		},
		{
			name:     "self reference is a cycle",
			root:     "demo-lead",
			rosters:  map[string][]string{"demo-lead": {"demo-lead"}},
			maxDepth: 3,
			wantErr:  "delegation cycle",
		},
		{
			name:     "depth exceeded",
			root:     "a",
			rosters:  map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"d"}, "d": nil},
			maxDepth: 2,
			wantErr:  "exceeds the maximum delegation depth",
		},
		{
			name:     "diamond is not a cycle",
			root:     "a",
			rosters:  map[string][]string{"a": {"b", "c"}, "b": {"d"}, "c": {"d"}, "d": nil},
			maxDepth: 3,
		},
		{
			name:     "unknown member: names the missing class and the path to it",
			root:     "demo-lead",
			rosters:  map[string][]string{"demo-lead": {"demo-absent"}},
			maxDepth: 3,
			wantErr:  `subagent "demo-absent" is not an AgentClass in this namespace (delegation path [demo-lead demo-absent])`,
		},
		{
			name:     "unknown member two hops down: the path names the member that reached it",
			root:     "demo-lead",
			rosters:  map[string][]string{"demo-lead": {"demo-writer", "demo-coder"}, "demo-writer": nil, "demo-coder": {"demo-absent"}},
			maxDepth: 3,
			wantErr:  `subagent "demo-absent" is not an AgentClass in this namespace (delegation path [demo-lead demo-coder demo-absent])`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRoster(tc.root, tc.rosters, tc.maxDepth)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestValidateSubagentModes(t *testing.T) {
	class := func(roster []string, modes map[string][]string) *spiceboxv1alpha1.AgentClass {
		return &spiceboxv1alpha1.AgentClass{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "demo-lead"},
			Spec:       spiceboxv1alpha1.AgentClassSpec{Subagents: roster, SubagentModes: modes},
		}
	}
	cases := []struct {
		name     string
		ac       *spiceboxv1alpha1.AgentClass
		wantMsgs []string // empty means the declaration must be accepted
	}{
		{
			// The Track 1a shape. Every manifest written before spec.subagentModes
			// existed looks exactly like this, and it must keep validating.
			name: "old-shape []string roster, no modes map: accepted",
			ac:   class([]string{"demo-coder", "demo-sre"}, nil),
		},
		{
			name: "no roster and no modes map: accepted",
			ac:   class(nil, nil),
		},
		{
			name: "every key on the roster, every value a mode: accepted",
			ac: class([]string{"demo-coder", "demo-sre"}, map[string][]string{
				"demo-coder": {spiceboxv1alpha1.SubagentModeChat},
				"demo-sre":   {spiceboxv1alpha1.SubagentModeTask, spiceboxv1alpha1.SubagentModeSingleTurn},
			}),
		},
		{
			name: "an empty mode list widens nothing and is accepted",
			ac:   class([]string{"demo-coder"}, map[string][]string{"demo-coder": {}}),
		},
		{
			name:     "key absent from spec.subagents: refused naming the dead entry",
			ac:       class([]string{"demo-coder"}, map[string][]string{"demo-sre": {spiceboxv1alpha1.SubagentModeChat}}),
			wantMsgs: []string{"demo-sre", "not in spec.subagents"},
		},
		{
			// The shape the unconditional call site exists for: gating this
			// check on a non-empty roster would let exactly this one through.
			name:     "modes declared with no roster at all: refused",
			ac:       class(nil, map[string][]string{"demo-coder": {spiceboxv1alpha1.SubagentModeChat}}),
			wantMsgs: []string{"demo-coder", "not in spec.subagents"},
		},
		{
			name:     "misspelled mode: refused naming the value and the valid set",
			ac:       class([]string{"demo-coder"}, map[string][]string{"demo-coder": {"chatt"}}),
			wantMsgs: []string{"chatt", "not a delegation mode", "single_turn"},
		},
		{
			name:     "empty-string mode: refused rather than read as the default",
			ac:       class([]string{"demo-coder"}, map[string][]string{"demo-coder": {""}}),
			wantMsgs: []string{"not a delegation mode"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, msg := validateSubagentModes(tc.ac)
			if len(tc.wantMsgs) == 0 {
				assert.Empty(t, reason, "a sound declaration must not mark the class invalid")
				assert.Empty(t, msg)
				return
			}
			require.Equal(t, spiceboxv1alpha1.ReasonRosterInvalid, reason,
				"a roster-shaped misconfiguration reuses the roster reason rather than minting a new one")
			for _, want := range tc.wantMsgs {
				assert.Contains(t, msg, want)
			}
		})
	}
}

// TestValidateSubagentModes_MessageIsStableAcrossRuns pins the sort in
// validateSubagentModes. Go randomizes map iteration, so an unsorted walk over
// a class with several bad entries would report a different one on each
// reconcile and rewrite the class's status condition every pass.
func TestValidateSubagentModes_MessageIsStableAcrossRuns(t *testing.T) {
	ac := &spiceboxv1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "demo-lead"},
		Spec: spiceboxv1alpha1.AgentClassSpec{
			SubagentModes: map[string][]string{
				"demo-alpha": {spiceboxv1alpha1.SubagentModeChat},
				"demo-bravo": {spiceboxv1alpha1.SubagentModeChat},
				"demo-delta": {spiceboxv1alpha1.SubagentModeChat},
			},
		},
	}
	_, first := validateSubagentModes(ac)
	require.NotEmpty(t, first, "every key here is off-roster, so this must be refused")
	for range 20 {
		_, again := validateSubagentModes(ac)
		require.Equal(t, first, again, "the reported offender must not depend on map iteration order")
	}
}

// TestSubagentsCapabilityProblem is MAJOR-2's durable half: the documented
// build flow (builder-agent skill) adds a roster entry without necessarily
// granting the subagents capability in the same step, which leaves a class
// that reconciles Valid=True but can never actually delegate — nothing
// warns the next author. This pins the pure check that feeds
// AgentClassConditionSubagentsCapabilityGranted.
func TestSubagentsCapabilityProblem(t *testing.T) {
	cases := []struct {
		name       string
		subagents  []string
		selector   *spiceboxv1alpha1.SubagentSelector
		caps       map[string]apiextensionsv1.JSON
		wantReason string
	}{
		{
			name: "no roster: nothing to warn about",
		},
		{
			name:      "roster present, capability granted: no warning",
			subagents: []string{"demo-coder"},
			caps:      map[string]apiextensionsv1.JSON{"subagents": {Raw: []byte(`{}`)}},
		},
		{
			name:      "roster present, capability explicitly disabled: still no warning — an author's deliberate choice, not an omission",
			subagents: []string{"demo-coder"},
			caps:      map[string]apiextensionsv1.JSON{"subagents": {Raw: []byte(`{"enabled":false}`)}},
		},
		{
			name:       "roster present, capability entry entirely absent: warns",
			subagents:  []string{"demo-coder"},
			wantReason: spiceboxv1alpha1.ReasonSubagentsCapabilityMissing,
		},
		{
			name:       "selector only, capability entry absent: warns — a selector is a roster too",
			selector:   &spiceboxv1alpha1.SubagentSelector{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}},
			wantReason: spiceboxv1alpha1.ReasonSubagentsCapabilityMissing,
		},
		{
			name:       "roster present, ONLY an unrelated capability granted: still warns",
			subagents:  []string{"demo-coder", "demo-writer"},
			caps:       map[string]apiextensionsv1.JSON{"knowledge": {Raw: []byte(`{}`)}},
			wantReason: spiceboxv1alpha1.ReasonSubagentsCapabilityMissing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := &spiceboxv1alpha1.AgentClass{
				Spec: spiceboxv1alpha1.AgentClassSpec{Subagents: tc.subagents, SubagentSelector: tc.selector, Capabilities: tc.caps},
			}
			reason, msg := subagentsCapabilityProblem(ac)
			if tc.wantReason == "" {
				assert.Empty(t, reason, "must not warn: msg=%q", msg)
				assert.Empty(t, msg)
				return
			}
			assert.Equal(t, tc.wantReason, reason)
			assert.Contains(t, msg, "subagents", "the message must name the missing capability")
			assert.Contains(t, msg, "delegate", "the message must say what the omission actually costs")
		})
	}
}

func TestValidateSubagentSelector(t *testing.T) {
	labelled := metav1.LabelSelector{MatchLabels: map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}}
	cases := []struct {
		name    string
		sel     *spiceboxv1alpha1.SubagentSelector
		wantMsg string // empty means accepted
	}{
		{name: "no selector: accepted"},
		{name: "label selector with modes: accepted",
			sel: &spiceboxv1alpha1.SubagentSelector{Selector: labelled, Modes: []string{spiceboxv1alpha1.SubagentModeTask, spiceboxv1alpha1.SubagentModeChat}}},
		{name: "empty selector: refused, it would match every class",
			sel: &spiceboxv1alpha1.SubagentSelector{}, wantMsg: "match every AgentClass"},
		{name: "only NotIn and DoesNotExist: refused, it would match classes that carry no label",
			sel: &spiceboxv1alpha1.SubagentSelector{Selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "team", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"internal"}},
				{Key: "retired", Operator: metav1.LabelSelectorOpDoesNotExist},
			}}}, wantMsg: "only excludes"},
		{name: "malformed expression: refused",
			sel: &spiceboxv1alpha1.SubagentSelector{Selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "team", Operator: "Sometimes"},
			}}}, wantMsg: "spec.subagentSelector.selector"},
		{name: "misspelled mode: refused naming it",
			sel: &spiceboxv1alpha1.SubagentSelector{Selector: labelled, Modes: []string{"chatt"}}, wantMsg: `"chatt"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{SubagentSelector: tc.sel}}
			reason, msg := validateSubagentSelector(ac)
			if tc.wantMsg == "" {
				assert.Empty(t, reason, "must be accepted: msg=%q", msg)
				return
			}
			assert.Equal(t, spiceboxv1alpha1.ReasonRosterInvalid, reason)
			assert.Contains(t, msg, tc.wantMsg)
		})
	}
}

func TestResolveSubagents(t *testing.T) {
	class := func(name, display, desc, identityMode string, delegable bool) spiceboxv1alpha1.AgentClass {
		ac := spiceboxv1alpha1.AgentClass{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
			Spec:       spiceboxv1alpha1.AgentClassSpec{DisplayName: display, Description: desc, IdentityMode: identityMode},
		}
		if delegable {
			ac.Labels = map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}
		}
		return ac
	}
	front := class("demo-front", "", "", spiceboxv1alpha1.IdentityModeAgent, true)
	front.Spec.Subagents = []string{"demo-writer"}
	front.Spec.SubagentModes = map[string][]string{"demo-writer": {spiceboxv1alpha1.SubagentModeTask}}
	front.Spec.SubagentSelector = &spiceboxv1alpha1.SubagentSelector{
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}},
		Modes:    []string{spiceboxv1alpha1.SubagentModeChat},
	}
	classes := []spiceboxv1alpha1.AgentClass{
		front,
		class("demo-writer", "Writer", "Drafts prose.", spiceboxv1alpha1.IdentityModeAgent, false),
		class("demo-coder", "Coder", "Fixes   code.\nRuns tests.", spiceboxv1alpha1.IdentityModeAgent, true),
		class("demo-asker", "Asker", "Picks an identity later.", spiceboxv1alpha1.IdentityModeAsk, true),
		class("demo-hidden", "Hidden", "Not labelled.", spiceboxv1alpha1.IdentityModeAgent, false),
	}

	roster, err := front.EffectiveRoster(classes)
	require.NoError(t, err)
	assert.Equal(t, []string{"demo-writer", "demo-asker", "demo-coder"}, roster,
		"named members first, then selector matches sorted; never the class itself or an unlabelled class")

	got, err := resolveSubagents(&front, roster, classes, false, mustPinVerdicts(t, &front, classes, false))
	require.NoError(t, err)
	assert.Equal(t, []spiceboxv1alpha1.ResolvedSubagent{
		{Name: "demo-coder", DisplayName: "Coder", Description: "Fixes   code.\nRuns tests.",
			Modes: []string{spiceboxv1alpha1.SubagentModeSingleTurn, spiceboxv1alpha1.SubagentModeChat}},
		{Name: "demo-writer", DisplayName: "Writer", Description: "Drafts prose.",
			Modes: []string{spiceboxv1alpha1.SubagentModeSingleTurn, spiceboxv1alpha1.SubagentModeTask}},
	}, got, "sorted by name; an ask-mode member is omitted because delegation to it is always refused")

	pinned, err := resolveSubagents(&front, roster, classes, true, mustPinVerdicts(t, &front, classes, true))
	require.NoError(t, err)
	assert.Equal(t, []spiceboxv1alpha1.ResolvedSubagent{
		{Name: "demo-writer", DisplayName: "Writer", Description: "Drafts prose.",
			Modes:   []string{spiceboxv1alpha1.SubagentModeSingleTurn, spiceboxv1alpha1.SubagentModeTask},
			Refusal: spiceboxv1alpha1.SubagentPinRefusalRequired},
	}, pinned, "pins required: a member reached only through the selector is omitted because it can never be pinned; an unpinned named member is still listed, carrying the refusal")
}

func TestSubagentSelectorProblem(t *testing.T) {
	selector := &spiceboxv1alpha1.SubagentSelector{
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}},
	}
	cases := []struct {
		name        string
		selector    *spiceboxv1alpha1.SubagentSelector
		requirePins bool
		wantReason  string
	}{
		{name: "no selector, pins required: nothing to warn about", requirePins: true},
		{name: "selector, pins not required: nothing to warn about", selector: selector},
		{name: "selector, pins required: SubagentSelectorPinsRequired", selector: selector, requirePins: true,
			wantReason: spiceboxv1alpha1.ReasonSubagentSelectorPinsRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{SubagentSelector: tc.selector}}
			reason, msg := subagentSelectorProblem(ac, tc.requirePins)
			assert.Equal(t, tc.wantReason, reason)
			if tc.wantReason == "" {
				assert.Empty(t, msg)
				return
			}
			assert.Contains(t, msg, "spec.subagentSelector", "the message must name the field that is inert")
			assert.Contains(t, msg, "spec.subagents", "the message must say how a class can still be reached")
		})
	}
}

func TestDependentClasses(t *testing.T) {
	class := func(name string, roster []string, selector bool) spiceboxv1alpha1.AgentClass {
		ac := spiceboxv1alpha1.AgentClass{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
			Spec:       spiceboxv1alpha1.AgentClassSpec{Subagents: roster},
		}
		if selector {
			ac.Spec.SubagentSelector = &spiceboxv1alpha1.SubagentSelector{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{spiceboxv1alpha1.LabelDelegable: "true"}},
			}
		}
		return ac
	}
	classes := []spiceboxv1alpha1.AgentClass{
		class("names-coder", []string{"demo-coder"}, false),
		class("names-other", []string{"demo-other"}, false),
		class("front-door", nil, true),
		class("demo-coder", nil, false),
	}
	var got []string
	for _, req := range dependentClasses(classes, "demo-coder") {
		got = append(got, req.Name)
	}
	assert.ElementsMatch(t, []string{"names-coder", "front-door"}, got,
		"a class naming the changed one, and every selector bearer whether or not it matches now (a removed label must still reach it)")
}

func TestValidateRoster_SelectorEdges(t *testing.T) {
	// a -> b -> c -> d, every hop through a selector on its own label: depth 3
	// passes at the operator's limit of 3 only if it stops there.
	hop := func(name, selects string) spiceboxv1alpha1.AgentClass {
		ac := spiceboxv1alpha1.AgentClass{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, Labels: map[string]string{"tier": name}},
		}
		if selects != "" {
			ac.Spec.SubagentSelector = &spiceboxv1alpha1.SubagentSelector{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{"tier": selects}},
			}
		}
		return ac
	}
	chain := []spiceboxv1alpha1.AgentClass{hop("a", "b"), hop("b", "c"), hop("c", "d"), hop("d", "")}
	require.NoError(t, ValidateRoster("a", spiceboxv1alpha1.EffectiveRosters(chain), 3), "three selector hops fit a depth of 3")
	err := ValidateRoster("a", spiceboxv1alpha1.EffectiveRosters(chain), 2)
	require.Error(t, err, "a selector hop counts toward depth like a named one")
	assert.Contains(t, err.Error(), "maximum delegation depth")

	// A sibling with an unusable selector contributes only its named roster;
	// the root's walk still runs.
	broken := hop("b", "")
	broken.Spec.SubagentSelector = &spiceboxv1alpha1.SubagentSelector{}
	broken.Spec.Subagents = []string{"d"}
	withBroken := []spiceboxv1alpha1.AgentClass{hop("a", "b"), broken, hop("d", "")}
	rosters := spiceboxv1alpha1.EffectiveRosters(withBroken)
	assert.Equal(t, []string{"d"}, rosters["b"], "an unusable selector adds no edges")
	assert.NoError(t, ValidateRoster("a", rosters, 3))
}

// mustPinVerdicts is namedSubagentPinVerdicts over a namespace's class list, for
// tests whose lookup cannot fail.
func mustPinVerdicts(t *testing.T, ac *spiceboxv1alpha1.AgentClass, classes []spiceboxv1alpha1.AgentClass, requirePins bool) map[string]spiceboxv1alpha1.SubagentPinVerdict {
	t.Helper()
	verdicts, err := namedSubagentPinVerdicts(ac, classesByName(classes), requirePins)
	require.NoError(t, err)
	return verdicts
}

// A failed class lookup is returned, never read as "not refused": a zero
// verdict would silently clear the SubagentsPinned warning and every mark.
func TestNamedSubagentPinVerdicts_LookupErrorIsReturned(t *testing.T) {
	boom := errors.New("read failed")
	ac := &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{
		Subagents: []string{"demo-coder@sha256:" + strings.Repeat("ab", 32)},
	}}
	verdicts, err := namedSubagentPinVerdicts(ac, func(string) (*spiceboxv1alpha1.AgentClass, error) { return nil, boom }, true)
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "demo-coder", "the error names the member whose pin could not be checked")
	assert.Nil(t, verdicts)
}

// The remedy each group of the SubagentsPinned message ends with, worded as the
// SubagentRequest controller's denial for the same refusal.
const (
	remRequired   = "(pin each as name@sha256:<digest>)"
	remConflict   = "(keep a single pin for each)"
	remUnrecorded = "(install each from a bundle with oap agent install, or drop the pin)"
	remMismatch   = "(reinstall each from the pinned bundle, or change the pin to the installed digest)"
)

func TestSubagentsPinnedProblem(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	otherDigest := "sha256:" + strings.Repeat("cd", 32)
	pin, otherPin := "@"+digest, "@"+otherDigest
	cases := []struct {
		name        string
		subagents   []string
		installed   map[string]string // class name -> recorded install digest; every named class exists
		requirePins bool
		wantReason  string
		wantMsg     string // a substring; empty means no message at all
		wantNotMsg  string
		wantNames   []string // every refused member, sorted: what the log line carries
	}{
		{name: "pins not required, unpinned members: nothing to warn about",
			subagents: []string{"demo-coder", "demo-writer"}},
		{name: "pins required, no roster: nothing to warn about", requirePins: true},
		{name: "pins required, every member pinned to its installed digest: nothing to warn about",
			subagents: []string{"demo-coder" + pin, "demo-writer" + pin}, requirePins: true,
			installed: map[string]string{"demo-coder": digest, "demo-writer": digest}},
		{name: "pins required, one unpinned beside a pinned one: SubagentsUnpinned naming only it",
			subagents: []string{"demo-writer" + pin, "demo-coder"}, requirePins: true,
			installed:  map[string]string{"demo-writer": digest},
			wantReason: spiceboxv1alpha1.ReasonSubagentsUnpinned,
			wantMsg:    "to 1 of the classes spec.subagents names — no pin, which settings require: demo-coder " + remRequired, wantNotMsg: "demo-writer"},
		{name: "pins required, several unpinned: SubagentsUnpinned naming them sorted",
			subagents: []string{"demo-writer", "demo-coder", "demo-analyst"}, requirePins: true,
			wantReason: spiceboxv1alpha1.ReasonSubagentsUnpinned,
			wantMsg:    "to 3 of the classes spec.subagents names — no pin, which settings require: demo-analyst, demo-coder, demo-writer " + remRequired},
		{name: "pins required, more unpinned than the message names: SubagentsUnpinned with the rest counted, all returned for the log",
			subagents: []string{"demo-g", "demo-f", "demo-e", "demo-d", "demo-c", "demo-b", "demo-a"}, requirePins: true,
			wantReason: spiceboxv1alpha1.ReasonSubagentsUnpinned,
			wantMsg:    "to 7 of the classes spec.subagents names — no pin, which settings require: demo-a, demo-b, demo-c, demo-d, demo-e and 2 more " + remRequired, wantNotMsg: "demo-f",
			wantNames: []string{"demo-a", "demo-b", "demo-c", "demo-d", "demo-e", "demo-f", "demo-g"}},
		{name: "pins required, one class named with two different pins: SubagentPinsConflicting naming it",
			subagents: []string{"demo-coder" + pin, "demo-coder" + otherPin, "demo-writer" + pin}, requirePins: true,
			installed:  map[string]string{"demo-coder": digest, "demo-writer": digest},
			wantReason: spiceboxv1alpha1.ReasonSubagentPinsConflicting,
			wantMsg:    "to 1 of the classes spec.subagents names — conflicting pins: demo-coder " + remConflict, wantNotMsg: "demo-writer"},
		{name: "pins not required, one class named with two different pins: SubagentPinsConflicting all the same",
			subagents:  []string{"demo-coder" + pin, "demo-coder" + otherPin, "demo-writer"},
			installed:  map[string]string{"demo-coder": digest},
			wantReason: spiceboxv1alpha1.ReasonSubagentPinsConflicting,
			wantMsg:    "to 1 of the classes spec.subagents names — conflicting pins: demo-coder " + remConflict, wantNotMsg: "demo-writer"},
		{name: "pins required, one class named twice with the same pin: nothing to warn about",
			subagents: []string{"demo-coder" + pin, "demo-coder" + pin}, requirePins: true,
			installed: map[string]string{"demo-coder": digest}},
		{name: "pins not required, pinned class with no install digest recorded: SubagentDigestsUnrecorded naming it",
			subagents:  []string{"demo-coder" + pin, "demo-writer"},
			wantReason: spiceboxv1alpha1.ReasonSubagentDigestsUnrecorded,
			wantMsg:    "to 1 of the classes spec.subagents names — pinned, but no install digest is recorded to check it against: demo-coder " + remUnrecorded, wantNotMsg: "demo-writer"},
		{name: "pins required, pinned class installed at another digest: SubagentDigestsMismatched naming it",
			subagents: []string{"demo-coder" + pin, "demo-writer" + pin}, requirePins: true,
			installed:  map[string]string{"demo-coder": otherDigest, "demo-writer": digest},
			wantReason: spiceboxv1alpha1.ReasonSubagentDigestsMismatched,
			wantMsg:    "to 1 of the classes spec.subagents names — installed digest does not match the pin: demo-coder " + remMismatch, wantNotMsg: "demo-writer"},
		{name: "pins required, one member of each kind: SubagentPinsRefused grouping them by problem in a fixed order",
			subagents: []string{
				"demo-mismatch" + pin, "demo-unrecorded" + pin, "demo-conflict" + pin, "demo-conflict" + otherPin, "demo-unpinned", "demo-fine" + pin,
			},
			requirePins: true,
			installed:   map[string]string{"demo-mismatch": otherDigest, "demo-conflict": digest, "demo-fine": digest},
			wantReason:  spiceboxv1alpha1.ReasonSubagentPinsRefused,
			wantMsg: "to 4 of the classes spec.subagents names — no pin, which settings require: demo-unpinned " + remRequired +
				"; conflicting pins: demo-conflict " + remConflict +
				"; pinned, but no install digest is recorded to check it against: demo-unrecorded " + remUnrecorded +
				"; installed digest does not match the pin: demo-mismatch " + remMismatch,
			wantNotMsg: "demo-fine",
			wantNames:  []string{"demo-conflict", "demo-mismatch", "demo-unpinned", "demo-unrecorded"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := &spiceboxv1alpha1.AgentClass{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "demo-lead"},
				Spec:       spiceboxv1alpha1.AgentClassSpec{Subagents: tc.subagents},
			}
			var classes []spiceboxv1alpha1.AgentClass
			for _, name := range ac.Spec.RosterNames() {
				member := spiceboxv1alpha1.AgentClass{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name}}
				if d := tc.installed[name]; d != "" {
					member.Status.OapInstall = &spiceboxv1alpha1.OapInstallStatus{Digest: d}
				}
				classes = append(classes, member)
			}
			reason, msg, names := subagentsPinnedProblem(mustPinVerdicts(t, ac, classes, tc.requirePins))
			assert.Equal(t, tc.wantReason, reason)
			if tc.wantNames != nil {
				assert.Equal(t, tc.wantNames, names, "only the refused members, sorted")
			}
			if tc.wantMsg == "" {
				assert.Empty(t, msg)
				assert.Empty(t, names)
				return
			}
			assert.Contains(t, msg, tc.wantMsg)
			assert.True(t, strings.HasSuffix(msg, ")"), "each group ends with its own remedy, and nothing generic follows: %q", msg)
			assert.NotContains(t, msg, "installed with", "no group is told to copy an install digest, which an unrecorded class does not have")
			if tc.wantNotMsg != "" {
				assert.NotContains(t, msg, tc.wantNotMsg)
			}
		})
	}
}

// The condition explains every way the shared pin check refuses, so a refusal
// added to that check cannot be left out of the warning.
func TestSubagentPinProblems_CoverEveryRefusal(t *testing.T) {
	for _, refusal := range spiceboxv1alpha1.SubagentPinRefusals() {
		t.Run(string(refusal)+": has a reason and a label", func(t *testing.T) {
			reason, msg, names := subagentsPinnedProblem(map[string]spiceboxv1alpha1.SubagentPinVerdict{
				"demo-coder": {Refusal: refusal},
			})
			assert.NotEmpty(t, reason)
			assert.Equal(t, []string{"demo-coder"}, names)
			assert.Regexp(t, `names — [a-z][^:]*: demo-coder \([a-z][^()]+\)$`, msg, "the member must appear under a labelled group, followed by its remedy")
		})
	}
}
