package v1alpha1

// SubagentPinRefusal is why the digest pin check refuses delegation to a
// class. The values are the SubagentRequest failure reasons, so the one name
// is what an operator sees on a denied request, on the delegating class's
// status and in its SubagentsPinned condition.
type SubagentPinRefusal string

const (
	// SubagentPinRefusalRequired: settings require digest-pinned delegation
	// and the delegating class has no pin for this class.
	SubagentPinRefusalRequired SubagentPinRefusal = "DigestPinRequired"
	// SubagentPinRefusalConflict: the delegating class names this class with
	// more than one distinct pin. A contradictory roster pins nothing.
	SubagentPinRefusalConflict SubagentPinRefusal = "DigestPinConflict"
	// SubagentPinRefusalClassMissing: the pinned class does not exist.
	SubagentPinRefusalClassMissing SubagentPinRefusal = "ClassMissing"
	// SubagentPinRefusalUnrecorded: the pinned class has no recorded install
	// digest to compare the pin with. An unpinned install cannot satisfy a
	// pinned entry.
	SubagentPinRefusalUnrecorded SubagentPinRefusal = "DigestUnrecorded"
	// SubagentPinRefusalMismatch: the pinned class's installed digest is not
	// the pinned one.
	SubagentPinRefusalMismatch SubagentPinRefusal = "DigestPinMismatch"
)

// SubagentPinRefusals is every way CheckSubagentPin refuses, in the order it
// checks them. Anything that explains a refusal to someone (a denial message,
// a condition, an agent's instructions) ranges over this in its tests, so a
// refusal added here cannot be left unexplained there.
func SubagentPinRefusals() []SubagentPinRefusal {
	return []SubagentPinRefusal{
		SubagentPinRefusalRequired,
		SubagentPinRefusalConflict,
		SubagentPinRefusalClassMissing,
		SubagentPinRefusalUnrecorded,
		SubagentPinRefusalMismatch,
	}
}

// SubagentPinVerdict is CheckSubagentPin's answer for one class. A value the
// controllers pass around, never stored on an object, so it gets no deepcopy.
// +kubebuilder:object:generate=false
type SubagentPinVerdict struct {
	// Refusal is why delegation is refused; empty when the pin check passes.
	Refusal SubagentPinRefusal
	// Pins are the distinct pins the delegating class declares for the class.
	Pins []string
	// InstalledDigest is the class's recorded install digest, when the check
	// got as far as reading it.
	InstalledDigest string
}

// Refused reports whether the pin check refuses delegation.
func (v SubagentPinVerdict) Refused() bool { return v.Refusal != "" }

// CheckSubagentPin decides whether the digest pin check lets this class
// delegate to the class called name. It is THE pin check: the SubagentRequest
// controller enforces its answer at delegation, and the AgentClass controller
// publishes the same answer ahead of time, so the two cannot disagree about
// which members are refused.
//
// requirePins is the resolved RequireSubagentDigestPins setting. target
// returns the class called name, or nil when it does not exist; it is called
// only when there is exactly one pin to compare, and its error is returned
// unchanged so a failed read is retried instead of being read as a refusal.
func (s *AgentClassSpec) CheckSubagentPin(name string, requirePins bool, target func() (*AgentClass, error)) (SubagentPinVerdict, error) {
	v := SubagentPinVerdict{Pins: s.RosterPins()[name]}
	switch {
	case len(v.Pins) == 0 && requirePins:
		v.Refusal = SubagentPinRefusalRequired
		return v, nil
	case len(v.Pins) == 0:
		return v, nil
	case len(v.Pins) > 1:
		v.Refusal = SubagentPinRefusalConflict
		return v, nil
	}
	class, err := target()
	if err != nil {
		return SubagentPinVerdict{}, err
	}
	switch {
	case class == nil:
		v.Refusal = SubagentPinRefusalClassMissing
	case class.Status.OapInstall == nil || class.Status.OapInstall.Digest == "":
		v.Refusal = SubagentPinRefusalUnrecorded
	default:
		v.InstalledDigest = class.Status.OapInstall.Digest
		if v.InstalledDigest != v.Pins[0] {
			v.Refusal = SubagentPinRefusalMismatch
		}
	}
	return v, nil
}
