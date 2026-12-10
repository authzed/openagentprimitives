package main

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// resolveBundleRuntimeIdentity resolves one ToolBundle's RuntimeIdentity
// through runner.BundleRuntimeIdentity and turns a failure to read the
// bundle's AgentIdentity into a session failure, the same way the
// session-level identity read does.
//
// A bare error here would leave the AgentSession with no Failed condition and
// the runner pod restarting on the same missing identity. failed=true means
// the session was failed and the caller must stop without an error; a
// non-nil error means even failing the session did not work.
func resolveBundleRuntimeIdentity(
	ctx context.Context,
	c client.Client,
	ns string,
	sessionRuntimeIdentity runner.RuntimeIdentity,
	sess *spiceboxv1alpha1.AgentSession,
	class *spiceboxv1alpha1.AgentClass,
	bundleCfg spiceboxv1alpha1.ToolBundle,
	effectiveMode string,
	failSession func(reason, message string) error,
) (id runner.RuntimeIdentity, failed bool, err error) {
	id, rerr := runner.BundleRuntimeIdentity(ctx, c, ns, sessionRuntimeIdentity, sess, class, bundleCfg, effectiveMode)
	if rerr == nil {
		return id, false, nil
	}
	if werr := failSession(spiceboxv1alpha1.ReasonAgentSessionBundleIdentityResolutionFailed,
		fmt.Sprintf("tool bundle %q: %s", bundleCfg.Name, rerr.Error())); werr != nil {
		return runner.RuntimeIdentity{}, false, werr
	}
	return runner.RuntimeIdentity{}, true, nil
}
