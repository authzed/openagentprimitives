package agentclass

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// agentIdentityUnusedProblem reports (reason, message) for
// AgentClassConditionAgentIdentityInUse, or ("","") when there is nothing to
// warn about: no spec.agentIdentity, a tool that consumes it
// (AgentClassSpec.ConsumesAgentIdentity), an identity that does not exist
// (nothing is bound, so nothing is wasted), or one carrying no credentials.
//
// The warning matters because an unconsumed identity is not merely inert: it
// is a credential bound to an agent that will never use it, and it usually
// means a tool ref was dropped from the class while the identity stayed. A
// non-NotFound Get error is returned so the caller can log it and leave the
// condition as it was rather than guess.
func agentIdentityUnusedProblem(ctx context.Context, reader client.Reader, ac *spiceboxv1alpha1.AgentClass) (reason, message string, err error) {
	if ac.Spec.AgentIdentity == "" || ac.Spec.ConsumesAgentIdentity() {
		return "", "", nil
	}
	var ai spiceboxv1alpha1.AgentIdentity
	if err := reader.Get(ctx, types.NamespacedName{Namespace: ac.Namespace, Name: ac.Spec.AgentIdentity}, &ai); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("get AgentIdentity %q: %w", ac.Spec.AgentIdentity, err)
	}
	if len(ai.Spec.Credentials) == 0 {
		return "", "", nil
	}
	names := make([]string, 0, len(ai.Spec.Credentials))
	for _, c := range ai.Spec.Credentials {
		names = append(names, c.Name)
	}
	return spiceboxv1alpha1.ReasonAgentIdentityUnused, fmt.Sprintf(
		"spec.agentIdentity %q carries credential(s) %s, but %s — %s",
		ac.Spec.AgentIdentity, strings.Join(names, ", "), whyUnused(&ac.Spec), unusedAdvice(&ac.Spec)), nil
}

// whyUnused says why no tool draws on the class identity, mirroring the
// branches of AgentClassSpec.ConsumesAgentIdentity, so the message names the
// actual cause rather than implying the class has no tools at all.
func whyUnused(spec *spiceboxv1alpha1.AgentClassSpec) string {
	switch {
	case spec.IdentityMode == spiceboxv1alpha1.IdentityModeUserPassthrough && (len(spec.MCPServers) > 0 || len(spec.ToolBundles) > 0):
		return "under identityMode userPassthrough its MCPServers and ToolBundles use the session user's credentials, and it offers no SidecarToolbox"
	case len(spec.ToolBundles) > 0:
		return "every ToolBundle names its own agentIdentity, and the class offers no MCPServer or SidecarToolbox"
	default:
		return "the class offers no MCPServer, ToolBundle, or SidecarToolbox that uses them"
	}
}

// unusedAdvice is the fix to suggest. identityMode ask|dynamic requires
// spec.agentIdentity (CEL on AgentClassSpec), so dropping it is not advice
// the apiserver would accept there.
func unusedAdvice(spec *spiceboxv1alpha1.AgentClassSpec) string {
	switch spec.IdentityMode {
	case spiceboxv1alpha1.IdentityModeAsk, spiceboxv1alpha1.IdentityModeDynamic:
		return fmt.Sprintf("add the tool that needs them; identityMode %s requires spec.agentIdentity, so to drop it, change identityMode first", spec.IdentityMode)
	default:
		return "add the tool that needs them, or drop spec.agentIdentity"
	}
}
