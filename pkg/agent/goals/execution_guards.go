package goals

import (
	"encoding/hex"
	"fmt"
	"strings"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// CheckExecutionGuards requires no widened session access and enforcing
// info-leakage, tool-call and plan gates, with fresh plans and no
// auto-approval. A goal's own class must pass it at consent, and so must the
// class of any agent a goal run delegates to, so an unattended run cannot
// reach an agent with looser gates than the one its managers reviewed.
func CheckExecutionGuards(class *v1.AgentClass) error {
	az := class.Spec.GetAuthz()
	if class.EffectiveSessionInteractPermission() != "" {
		return fmt.Errorf("%w: goal reports require a class without widened session access", ErrDenied)
	}
	if az.InformationLeakage.ResolvedMode() != "enforcing" || (az.GetToolCalls().Mode != "" && az.GetToolCalls().Mode != "enforcing") || az.PlanGate == nil || az.PlanGate.Mode != "enforcing" || az.PlanGate.RequirePlan == nil || !*az.PlanGate.RequirePlan || az.PlanGate.Rendering == nil || az.PlanGate.Rendering.MaxAutoApproveHandles != 0 {
		return fmt.Errorf("%w: execution requires enforcing fresh plans and tool guards", ErrDenied)
	}
	return nil
}

// CheckSkillsCommitPinned requires every skill the class loads to pin a
// commit: a mutable branch cannot be the version anyone reviewed.
func CheckSkillsCommitPinned(class *v1.AgentClass) error {
	for _, skill := range class.Spec.Skills {
		_, ref, ok := strings.Cut(skill.Ref, "@")
		decoded, err := hex.DecodeString(ref)
		if !ok || err != nil || len(decoded) != 20 {
			return fmt.Errorf("%w: execution skills must pin a commit", ErrDenied)
		}
	}
	return nil
}

// CheckRunsOwnedByManagers refuses a class whose session-owner policy would be
// applied ahead of the goal's managers as the owner of a goal run, or of a
// goal run's child. It asks the same resolver the operator writes those owners
// with (v1alpha1.ResolveGoalRunOwner), so any ceiling mode that outranks the
// goal there is refused here, not only the ones named today. It asks about the
// ceiling alone: identity mode is refused by its own checks (a group goal's
// class must act as the agent; a delegation that would act as a person is
// refused as widening identity). A group goal's class must pass it, and so
// must the class of any agent a goal run delegates to: a child the managers
// cannot own has no owner at all, and its approvals reach nobody.
func CheckRunsOwnedByManagers(class *v1.AgentClass) error {
	ceiling := class.Spec.GetOwnerCeiling()
	const probe = "goal:probe#manage"
	if owner, src, err := v1.ResolveGoalRunOwner(v1.IdentityModeAgent, probe, ceiling); err == nil && src == v1.OwnerSourceGoal && owner == probe {
		return nil
	}
	mode := "ownerCeiling"
	switch {
	case ceiling == nil:
	case ceiling.Fixed != "":
		mode = "fixed"
	case ceiling.StarterOnly:
		mode = "starterOnly"
	}
	return fmt.Errorf("%w: runs must be owned by the goal's managers; this agent's session-owner policy (%s) would override them", ErrDenied, mode)
}
