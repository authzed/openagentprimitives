package v1alpha1

import (
	"errors"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// LabelDelegable is the conventional label a specialist AgentClass carries to
// opt into front-door delegation. Nothing reads it specially: a
// spec.subagentSelector names whichever labels it likes, and this is the one
// the docs and examples use.
const LabelDelegable = "agentprimitives.authzed.com/delegable"

// ErrEmptySubagentSelector refuses a selector that would match every class in
// the namespace.
var ErrEmptySubagentSelector = errors.New("spec.subagentSelector.selector is empty, which would match every AgentClass in the namespace; name the labels a delegable class carries")

// ErrNegativeOnlySubagentSelector refuses a selector that only excludes. NotIn
// and DoesNotExist both match a class that never carried the label, so such a
// selector would add classes nobody opted in.
var ErrNegativeOnlySubagentSelector = errors.New("spec.subagentSelector.selector only excludes (NotIn, DoesNotExist), which would match AgentClasses that carry no label at all; add a matchLabels entry or an In or Exists expression naming the label a delegable class carries")

// Compile turns the selector into a labels.Selector, refusing an empty one and
// one with no positive requirement.
func (s *SubagentSelector) Compile() (labels.Selector, error) {
	if s == nil {
		return labels.Nothing(), nil
	}
	if len(s.Selector.MatchLabels) == 0 && len(s.Selector.MatchExpressions) == 0 {
		return nil, ErrEmptySubagentSelector
	}
	sel, err := metav1.LabelSelectorAsSelector(&s.Selector)
	if err != nil {
		return nil, fmt.Errorf("spec.subagentSelector.selector: %w", err)
	}
	if !s.requiresALabel() {
		return nil, ErrNegativeOnlySubagentSelector
	}
	return sel, nil
}

// requiresALabel reports whether the selector has at least one requirement a
// class can only meet by carrying a label: a matchLabels entry, or an In or
// Exists expression. That requirement is the matched class's half of the
// opt-in.
func (s *SubagentSelector) requiresALabel() bool {
	if len(s.Selector.MatchLabels) > 0 {
		return true
	}
	return slices.ContainsFunc(s.Selector.MatchExpressions, func(r metav1.LabelSelectorRequirement) bool {
		return r.Operator == metav1.LabelSelectorOpIn || r.Operator == metav1.LabelSelectorOpExists
	})
}

// DelegatesAtAll reports whether the spec declares any way to delegate: a
// named roster or a selector. A selector that currently matches nothing still
// counts — the class is a front door waiting for specialists.
func (s *AgentClassSpec) DelegatesAtAll() bool {
	return s != nil && (len(s.RosterNames()) > 0 || s.SubagentSelector != nil)
}

// SelectsSubagent reports whether ac's selector matches child. Never the class
// itself, never another namespace. False with no error when ac has no
// selector.
func (ac *AgentClass) SelectsSubagent(child *AgentClass) (bool, error) {
	if ac == nil || child == nil || ac.Spec.SubagentSelector == nil {
		return false, nil
	}
	if child.Namespace != ac.Namespace || child.Name == ac.Name {
		return false, nil
	}
	sel, err := ac.Spec.SubagentSelector.Compile()
	if err != nil {
		return false, err
	}
	return ac.matches(sel, child), nil
}

// matches is SelectsSubagent against an already-compiled selector, so a
// caller walking a whole namespace compiles once.
func (ac *AgentClass) matches(sel labels.Selector, child *AgentClass) bool {
	return child.Namespace == ac.Namespace && child.Name != ac.Name && sel.Matches(labels.Set(child.Labels))
}

// EffectiveRoster is ac's named roster followed by the classes its selector
// matches among classes, sorted by name, deduplicated, never including ac.
// classes is ac's namespace's AgentClass list; entries from elsewhere are
// ignored. Errors only on an unusable selector.
func (ac *AgentClass) EffectiveRoster(classes []AgentClass) ([]string, error) {
	out := slices.Clone(ac.Spec.RosterNames())
	if ac.Spec.SubagentSelector == nil {
		return out, nil
	}
	sel, err := ac.Spec.SubagentSelector.Compile()
	if err != nil {
		return nil, err
	}
	var matched []string
	for i := range classes {
		if ac.matches(sel, &classes[i]) && !slices.Contains(out, classes[i].Name) {
			matched = append(matched, classes[i].Name)
		}
	}
	slices.Sort(matched)
	return append(out, slices.Compact(matched)...), nil
}

// EffectiveRosters maps every class in classes to its effective roster, the
// input agentclass.ValidateRoster walks. A class whose own selector is
// unusable contributes only its named roster: that class is refused at its own
// admission and every selector-based delegation from it is refused, so the
// edges it cannot use are not edges of the graph. The caller resolves the
// ROOT's roster with EffectiveRoster first, so the root's own error is never
// swallowed here.
func EffectiveRosters(classes []AgentClass) map[string][]string {
	out := make(map[string][]string, len(classes))
	for i := range classes {
		roster, err := classes[i].EffectiveRoster(classes)
		if err != nil {
			roster = classes[i].Spec.RosterNames()
		}
		out[classes[i].Name] = roster
	}
	return out
}

// PermittedSubagentModesFor is PermittedSubagentModes widened by the selector:
// when selected is true (the caller established that ac's selector matches
// child), single_turn plus the selector's declared modes join whatever the
// named roster permits. Nil when child is neither named nor selected, so a mode
// check fails closed on its own. Unrecognized mode strings never widen.
func (ac *AgentClass) PermittedSubagentModesFor(child string, selected bool) []string {
	out := ac.Spec.PermittedSubagentModes(child)
	if !selected || ac.Spec.SubagentSelector == nil {
		return out
	}
	if !slices.Contains(out, SubagentModeSingleTurn) {
		out = append([]string{SubagentModeSingleTurn}, out...)
	}
	for _, m := range ac.Spec.SubagentSelector.Modes {
		if IsSubagentMode(m) && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}
