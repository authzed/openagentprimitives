package toolcall

import (
	"context"
	"fmt"
	"slices"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ExecutionLeaseRuntime is implemented on the trusted host bridge, never in a
// guest. Challenges begin at the host's monotonic clock before any RPC. The host
// verifies and arms its independent supervisor before acknowledging acceptance.
// Task 8 supplies transport; a runtime lacking this contract cannot boot.
type ExecutionLeaseRuntime interface {
	ExecutionChallenge(context.Context, sandboxkinds.Handle, executionlease.Scope, time.Time) (executionlease.RenewalRequest, error)
	AcceptExecutionGrant(context.Context, sandboxkinds.Handle, executionlease.Grant) error
}

func (r *Reconciler) renewExecutionLease(ctx context.Context, tc *api.ToolCall, rt sandboxkinds.Runtime, h sandboxkinds.Handle) error {
	host, ok := rt.(ExecutionLeaseRuntime)
	if !ok {
		return fmt.Errorf("invocation runtime lacks host execution lease verification")
	}
	if r.APIReader == nil || r.ExecutionSigner == nil || r.ExecutionAuthority.Name == "" {
		return fmt.Errorf("invocation execution authority is not configured")
	}
	var install api.SandboxExecutionAuthority
	if err := r.APIReader.Get(ctx, r.ExecutionAuthority, &install); err != nil {
		return err
	}
	e := tc.Status.Execution
	if e == nil {
		return fmt.Errorf("missing immutable attempt")
	}
	if e.InstallationID != install.Spec.InstallationID || e.ExecutionAuthorityUID != install.UID {
		return fmt.Errorf("invocation installation identity changed")
	}
	scope := executionlease.Scope{InstallationID: e.InstallationID, OwnerUID: string(e.OwnerUID), ToolCallUID: string(tc.UID), AttemptID: e.AttemptID, PolicyDigest: e.PolicyDigest}
	request, err := host.ExecutionChallenge(ctx, h, scope, e.AbsoluteDeadline.Time)
	if err != nil {
		return err
	}
	if request.Scope != scope || !request.AbsoluteExpiry.Equal(e.AbsoluteDeadline.Time) {
		return fmt.Errorf("host challenge changed immutable execution scope")
	}
	grant, err := r.RenewExecutionLease(ctx, client.ObjectKeyFromObject(tc), request)
	if err != nil {
		return err
	}
	return host.AcceptExecutionGrant(ctx, h, grant)
}

// RenewExecutionLease is the controller-owned issuance seam for the authenticated
// Desktop bridge. Task 8 must authenticate installation identity before calling;
// request data alone never selects the configured installation or signing key.
func (r *Reconciler) RenewExecutionLease(ctx context.Context, key client.ObjectKey, request executionlease.RenewalRequest) (executionlease.Grant, error) {
	if r.APIReader == nil || r.ExecutionSigner == nil {
		return executionlease.Grant{}, fmt.Errorf("execution issuance is not configured")
	}
	authority := &executionlease.KubernetesAuthority{Client: r.Client, Reader: r.APIReader, Installation: r.ExecutionAuthority, Check: func(ctx context.Context, req executionlease.RenewalRequest) error {
		var tc api.ToolCall
		if err := r.APIReader.Get(ctx, key, &tc); err != nil {
			return err
		}
		e := tc.Status.Execution
		var installation api.SandboxExecutionAuthority
		if err := r.APIReader.Get(ctx, r.ExecutionAuthority, &installation); err != nil {
			return err
		}
		if e != nil && (e.InstallationID != installation.Spec.InstallationID || e.ExecutionAuthorityUID != installation.UID || e.AuthorityGeneration != installation.Status.AuthorityGeneration) {
			return fmt.Errorf("invocation installation identity changed")
		}
		if e == nil || string(tc.UID) != req.Scope.ToolCallUID || string(e.OwnerUID) != req.Scope.OwnerUID || e.AttemptID != req.Scope.AttemptID || e.PolicyDigest != req.Scope.PolicyDigest || !e.AbsoluteDeadline.Time.Equal(req.AbsoluteExpiry) {
			return fmt.Errorf("immutable execution identity mismatch")
		}
		if !tc.DeletionTimestamp.IsZero() || tc.TerminalCondition() != "" || e.StopRequestedAt != nil || e.RevocationState != "" || e.CleanupCompletedAt != nil {
			return fmt.Errorf("execution attempt ended or revoked")
		}
		if len(tc.Spec.Credentials) > 0 {
			return fmt.Errorf("invocation credential descriptors are forbidden")
		}
		if err := r.invocationAuthority(ctx, &tc); err != nil {
			return err
		}
		return r.checkExecutionToolStanding(ctx, &tc)
	}}
	issuer := executionlease.Issuer{Signer: r.ExecutionSigner, Authority: authority, Now: r.Now}
	return issuer.Renew(ctx, request)
}
func (r *Reconciler) checkExecutionToolStanding(ctx context.Context, tc *api.ToolCall) error {
	var cluster api.ClusterAgentSettings
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: api.ClusterAgentSettingsName}, &cluster)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	var namespace api.AgentSettings
	err = r.APIReader.Get(ctx, client.ObjectKey{Namespace: tc.Namespace, Name: api.AgentSettingsName}, &namespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	for _, limits := range []*api.SettingsLimits{cluster.Spec.Limits, namespace.Spec.Limits} {
		if limits != nil && limits.AllowedToolkits != nil && !slices.Contains(*limits.AllowedToolkits, tc.Spec.Tool) {
			return fmt.Errorf("tool origin toolkit/%s withdrawn", tc.Spec.Tool)
		}
	}
	return nil
}
