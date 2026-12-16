package main

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/agent/runner"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// resolveBundleRuntimeIdentity resolves one ToolBundle's RuntimeIdentity
// through runner.BundleRuntimeIdentity and turns a DEFINITIVE failure to read
// the bundle's AgentIdentity into a session failure, the same way the
// session-level identity read does.
//
// Only NotFound and Forbidden fail the session: the identity does not exist,
// or this runner is not allowed to read it, and retrying cannot change either.
// Every other error (a timeout, a 429 or 5xx, a cancelled context) is
// returned, so the runner exits non-zero and its pod restarts and retries; a
// transient API hiccup must not fail a session whose identity is fine.
//
// failed=true means the session was failed and the caller must stop without
// an error; a non-nil error means the caller must return it.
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
	if !apierrors.IsNotFound(rerr) && !apierrors.IsForbidden(rerr) {
		return runner.RuntimeIdentity{}, false, rerr
	}
	// rerr already names the identity and the bundle.
	if werr := failSession(spiceboxv1alpha1.ReasonAgentSessionBundleIdentityResolutionFailed, rerr.Error()); werr != nil {
		return runner.RuntimeIdentity{}, false, werr
	}
	return runner.RuntimeIdentity{}, true, nil
}
