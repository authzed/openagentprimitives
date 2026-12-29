//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os/exec"
	"reflect"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func adminStopArgs(support string) []string {
	return []string{"desktop", "--support-dir", support, "execution", "stop"}
}

func startPrivateAdminStop(ctx context.Context, executable, support string, env []string, start func(*exec.Cmd) error, now func() time.Time, boundary func() error) (func() adminStopCommandResult, error) {
	cmd := exec.CommandContext(ctx, executable, adminStopArgs(support)...)
	cmd.Env = env
	cmd.Stdout = io.Discard
	var buf bytes.Buffer
	diagnostic := newDiagnosticWriter(&buf, 1024)
	cmd.Stderr = diagnostic
	failure := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("private execution stop failed: %s; stderr=%s", invocationDiagnostic(err.Error(), 256), buf.String())
	}
	if err := boundary(); err != nil {
		return nil, errors.Join(err, diagnostic.Close())
	}
	if err := start(cmd); err != nil {
		closeErr := diagnostic.Close()
		return nil, errors.Join(failure(err), closeErr)
	}
	return func() adminStopCommandResult {
		err := cmd.Wait()
		finished := now() // actual Wait return, BEFORE formatting/persistence/observation
		closeErr := diagnostic.Close()
		return adminStopCommandResult{finishedAt: finished, err: errors.Join(failure(err), closeErr)}
	}, nil
}

func pauseAdminObservation(ctx context.Context) error {
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (h *nativeHarness) runAdminStopInvocation(t *testing.T, ctx context.Context, c client.Client, f invocationFixture, owner metav1.OwnerReference, authority api.SandboxExecutionAuthority) {
	t.Helper()
	// Record exact existing authority-owned relay before invoking the user action.
	key := client.ObjectKey{Namespace: authority.Namespace, Name: authority.Name + "-relay"}
	var policy networkingv1.NetworkPolicy
	require.NoError(t, c.Get(ctx, key, &policy))
	require.NotEmpty(t, policy.UID)
	require.Equal(t, authority.Spec.InstallationID, policy.Annotations["oap.authzed.com/desktop-execution-installation"])
	require.Len(t, policy.OwnerReferences, 1)
	require.Equal(t, authority.UID, policy.OwnerReferences[0].UID)
	require.Equal(t, "SandboxExecutionAuthority", policy.OwnerReferences[0].Kind)
	require.Equal(t, map[string]string{"app.kubernetes.io/name": "spicebox-operator"}, policy.Spec.PodSelector.MatchLabels)
	require.Empty(t, policy.Spec.PodSelector.MatchExpressions)
	require.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, policy.Spec.PolicyTypes)
	require.Len(t, policy.Spec.Egress, 1)
	require.Len(t, policy.Spec.Egress[0].Ports, 1)
	require.NotNil(t, policy.Spec.Egress[0].Ports[0].Port)
	require.Equal(t, int32(5053), policy.Spec.Egress[0].Ports[0].Port.IntVal)
	require.NotNil(t, policy.Spec.Egress[0].Ports[0].Protocol)
	require.Equal(t, corev1.ProtocolTCP, *policy.Spec.Egress[0].Ports[0].Protocol)
	require.Len(t, policy.Spec.Egress[0].To, 1)
	require.NotNil(t, policy.Spec.Egress[0].To[0].IPBlock)
	prefix, err := netip.ParsePrefix(policy.Spec.Egress[0].To[0].IPBlock.CIDR)
	require.NoError(t, err)
	require.True(t, prefix.Addr().Is4() && prefix.Addr().IsPrivate() && prefix.Bits() == 32)
	endpoint := "https://" + prefix.Addr().String() + ":5053"
	require.NoError(t, validateAdminStopRelay(policy, policy, authority, endpoint))
	var transport corev1.Secret
	transportKey := client.ObjectKey{Namespace: authority.Namespace, Name: authority.Spec.TransportSecretName}
	require.NoError(t, c.Get(ctx, transportKey, &transport))
	require.NotEmpty(t, transport.UID)
	require.True(t, string(transport.Data["endpoint"]) == endpoint, "pinned transport endpoint differs from owned policy")
	retainedRelay := func(ctx context.Context) error {
		var current networkingv1.NetworkPolicy
		if err := c.Get(ctx, key, &current); err != nil {
			return err
		}
		if err := validateAdminStopRelay(policy, current, authority, endpoint); err != nil {
			return err
		}
		var pinned corev1.Secret
		if err := c.Get(ctx, transportKey, &pinned); err != nil {
			return err
		}
		if pinned.UID != transport.UID || !pinned.DeletionTimestamp.IsZero() || !reflect.DeepEqual(pinned.Data, transport.Data) {
			return fmt.Errorf("retained authenticated relay transport changed")
		}
		return nil
	}
	var nonceBytes [32]byte
	_, err = rand.Read(nonceBytes[:])
	require.NoError(t, err)
	nonce := hex.EncodeToString(nonceBytes[:])
	sum := sha256.Sum256([]byte(nonce))
	tc := newAdminStopCall(f, owner, 0, nonce)
	require.NoError(t, c.Create(ctx, tc))
	h.report.Invocations = append(h.report.Invocations, invocationEvidence{Name: tc.Name, ToolCallUID: string(tc.UID), AdminStop: &adminStopEvidence{MarkerSHA256: hex.EncodeToString(sum[:])}})
	e := &h.report.Invocations[len(h.report.Invocations)-1]
	stop := e.AdminStop
	require.NoError(t, h.persist())
	var original host.Record
	var originalBinding string
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 450*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := checkParkedOwner(ctx, c, f.owner); err != nil {
			return false, err
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(tc), tc); err != nil {
			return false, err
		}
		if err := observeInvocationStatus(tc, e, h.persist); err != nil {
			return false, err
		}
		r, ready, err := pollAdminStopPreAction(h.support, tc, stop, h.persist, time.Now)
		if err != nil || !ready {
			return false, err
		}
		if err := h.captureInvocationBirth(ctx, r, e); err != nil {
			return false, err
		}
		if e.Physical.PID == 0 || e.Helper.PID == 0 || e.Supervisor.PID == 0 {
			return false, nil
		}
		found, n, err := readAdminStopMarker(h.support, r.Ownership.Directory, nonce)
		stop.MarkerBytes = n
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
		// Reader has already closed. Require the same actors STILL live at the gate.
		for _, id := range []native.ProcessIdentity{e.Physical, e.Helper, e.Supervisor} {
			actual, err := native.AcceptanceObserveProcess(id.PID)
			if err != nil {
				return false, err
			}
			if actual != id {
				return false, fmt.Errorf("owned birth changed before stop")
			}
		}
		if tc.Status.Execution == nil || tc.Status.Execution.AbsoluteDeadline.IsZero() || time.Until(tc.Status.Execution.AbsoluteDeadline.Time) < 30*time.Second {
			return false, fmt.Errorf("insufficient deadline for selected stop")
		}
		stop.BirthsCaptured = true
		stop.MarkerObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
		original = r
		originalBinding = tc.Status.Execution.Sandbox.Ref
		return true, h.persist()
	}))
	require.Contains(t, tc.Finalizers, api.FinalizerToolCall, "original active attempt must have its controller finalizer")
	require.Equal(t, authority.Spec.InstallationID, tc.Status.Execution.InstallationID)
	require.Equal(t, authority.UID, tc.Status.Execution.ExecutionAuthorityUID)
	require.Equal(t, f.owner.UID, tc.Status.Execution.OwnerUID)
	require.NoError(t, performAdminStop(ctx, stop, adminStopOperations{
		now: time.Now, pause: pauseAdminObservation,
		revalidate: func(ctx context.Context) error {
			if err := c.Get(ctx, client.ObjectKeyFromObject(tc), tc); err != nil {
				return err
			}
			if err := persistInvocationStatus(tc, e, func() error { return nil }); err != nil {
				return err
			}
			if tc.Status.Execution == nil || time.Until(tc.Status.Execution.AbsoluteDeadline.Time) < 30*time.Second {
				return fmt.Errorf("insufficient deadline at stop launch")
			}
			// All reads finish BEFORE the actual launch sample. Re-read the bound
			// journal after checking births, so a marker-time snapshot cannot pass.
			for _, id := range []native.ProcessIdentity{e.Physical, e.Helper, e.Supervisor} {
				actual, err := native.AcceptanceObserveProcess(id.PID)
				if err != nil {
					return err
				}
				if actual != id {
					return fmt.Errorf("owned birth changed at stop launch")
				}
			}
			current, err := readInvocationRecord(h.support, tc)
			if err != nil {
				return err
			}
			return validateAdminStopLaunch(original, current, tc)
		},
		start: func(ctx context.Context, boundary func() error) (func() adminStopCommandResult, error) {
			return startPrivateAdminStop(ctx, h.cmd.Path, h.support, h.cmd.Env, func(cmd *exec.Cmd) error { return cmd.Start() }, time.Now, boundary)
		},
		absent: func() (bool, error) { return native.AcceptanceProcessAbsent(e.Physical) },
	}, h.persist))
	// Require independent host cleanup AND real controller HostConfirmed proof.
	// The exact owned authenticated relay remains available for cleanup observation.
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 60*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(tc), tc); err != nil {
			return false, err
		}
		if err := persistInvocationStatus(tc, e, h.persist); err != nil {
			return false, err
		}
		r, err := readInvocationRecord(h.support, tc)
		if err != nil {
			return false, err
		}
		if r.Scope != original.Scope || r.Ownership != original.Ownership {
			return false, fmt.Errorf("stopped invocation rebound")
		}
		if !r.State.Revoked {
			return false, nil
		}
		ready, err := h.observeHostInvocationCleanup(r, e)
		if err != nil || !ready {
			return false, err
		}
		if !apimeta.IsStatusConditionTrue(tc.Status.Conditions, api.ToolCallConditionFailed) {
			return false, nil
		}
		if err := validateAdminStopTerminal(tc, original.Scope.AttemptID, originalBinding, endpoint); err != nil {
			return false, err
		}
		if err := validateAdminStopChronology(stop.requestedAt, original, r); err != nil {
			return false, err
		}
		if err := validateAdminStopControllerCleanup(tc, r); err != nil {
			// Pending controller reconciliation is retried; a completed but
			// contradictory confirmation is a first failure, not a timeout.
			if tc.Status.Execution.CleanupState == "complete" {
				return false, err
			}
			return false, nil
		}
		if err := retainedRelay(ctx); err != nil {
			return false, err
		}
		stop.OriginalRevoked = true
		stop.OriginalGeneration = r.State.Generation
		stop.HostRevokedAt = r.State.RevokedAt.UTC().Format(time.RFC3339Nano)
		stop.CleanupElapsedNs = time.Since(stop.requestedAt).Nanoseconds()
		stop.ControllerCleanupObserved = true
		stop.ControllerRevokedAt = tc.Status.Execution.RevokedAt.UTC().Format(time.RFC3339Nano)
		e.ControllerTerminatedAt = tc.Status.Execution.TerminatedAt.UTC().Format(time.RFC3339Nano)
		e.ControllerCleanedAt = tc.Status.Execution.CleanupCompletedAt.UTC().Format(time.RFC3339Nano)
		return true, h.persist()
	}))
	require.NoError(t, readAdminStopDisabled(h.support, authority.Spec.InstallationID))
	stop.Disabled = true
	require.NoError(t, retainedRelay(ctx))
	stop.RelayPolicyRetained = true
	require.NoError(t, checkAdminStopInventory(h.support, original.Ownership.Handle))
	// A new validated intent must receive the exact authenticated broker denial.
	// Its possible pending cleanup/finalizer is separate from the original call.
	refused := newAdminStopCall(f, owner, 1, nonce)
	require.NoError(t, c.Create(ctx, refused))
	stop.RefusalName = refused.Name
	stop.RefusalUID = string(refused.UID)
	require.NoError(t, h.persist())
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 60*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := checkAdminStopInventory(h.support, original.Ownership.Handle); err != nil {
			return false, err
		}
		if err := readAdminStopDisabled(h.support, authority.Spec.InstallationID); err != nil {
			return false, err
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(refused), refused); err != nil {
			return false, err
		}
		var observation invocationEvidence
		if err := persistInvocationStatus(refused, &observation, func() error { stop.RefusalObservation = observation.APIObservation; return h.persist() }); err != nil {
			return false, err
		}
		if refused.Status.Execution != nil && refused.Status.Execution.Sandbox != nil {
			return false, fmt.Errorf("post-stop call acquired a binding")
		}
		if !apimeta.IsStatusConditionTrue(refused.Status.Conditions, api.ToolCallConditionFailed) {
			return false, nil
		}
		if err := validateAdminStopRefusal(refused, endpoint); err != nil {
			return false, err
		}
		if refused.Status.Execution.OwnerUID != f.owner.UID || refused.Status.Execution.InstallationID != authority.Spec.InstallationID || refused.Status.Execution.ExecutionAuthorityUID != authority.UID {
			return false, fmt.Errorf("refusal intent scope differs from owned authority")
		}
		stop.RefusalKind = "StoppedHostUnknownRecoveryDenied"
		stop.ExplicitHostAdmissionRejection = true
		stop.RefusalCleanupState = invocationDiagnostic(refused.Status.Execution.CleanupState, 128)
		stop.RefusalFinalizerPresent = false
		for _, finalizer := range refused.Finalizers {
			if finalizer == api.FinalizerToolCall {
				stop.RefusalFinalizerPresent = true
			}
		}
		return true, h.persist()
	}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(tc), tc))
	require.NoError(t, validateAdminStopTerminal(tc, original.Scope.AttemptID, originalBinding, endpoint))
	require.NoError(t, persistInvocationStatus(tc, e, h.persist))
	retained, err := readInvocationRecord(h.support, tc)
	require.NoError(t, err)
	require.Equal(t, original.Scope, retained.Scope)
	require.Equal(t, original.Ownership, retained.Ownership)
	require.Equal(t, host.Gone, retained.State.Phase)
	require.True(t, retained.State.Revoked)
	require.Empty(t, retained.State.Error)
	require.GreaterOrEqual(t, retained.State.Generation, stop.OriginalGeneration)
	require.NoError(t, validateAdminStopChronology(stop.requestedAt, original, retained))
	require.NoError(t, validateAdminStopControllerCleanup(tc, retained))
	require.NoError(t, checkAdminStopInventory(h.support, original.Ownership.Handle))
	stop.NoNewDomain = true
	require.NoError(t, readAdminStopDisabled(h.support, authority.Spec.InstallationID))
	require.NoError(t, retainedRelay(ctx))
	// Retain the original terminal/cleanup snapshot, then use ordinary UID-bound
	// deletion to prove the controller releases its finalizer after real cleanup.
	originalUID := tc.UID
	require.NoError(t, c.Delete(ctx, tc, client.Preconditions{UID: &originalUID}))
	require.NoError(t, wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		var remaining api.ToolCall
		err := c.Get(ctx, client.ObjectKeyFromObject(tc), &remaining)
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if remaining.UID != originalUID {
			return false, fmt.Errorf("original ToolCall identity replaced during finalizer observation")
		}
		return false, nil
	}))
	stop.OriginalFinalizerReleased = true
	retained, err = readInvocationRecord(h.support, tc)
	require.NoError(t, err)
	require.True(t, retained.Scope == original.Scope && retained.Ownership == original.Ownership, "retained stopped attempt scope/ownership changed after finalizer release")
	require.GreaterOrEqual(t, retained.State.Generation, stop.OriginalGeneration)
	require.NoError(t, validateAdminStopChronology(stop.requestedAt, original, retained))
	cleaned, err := h.observeHostInvocationCleanup(retained, e)
	require.NoError(t, err)
	require.True(t, cleaned, "all captured actors and owned domain must remain absent")
	require.NoError(t, checkAdminStopInventory(h.support, original.Ownership.Handle))
	require.NoError(t, readAdminStopDisabled(h.support, authority.Spec.InstallationID))
	require.NoError(t, retainedRelay(ctx))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(refused), refused))
	require.NoError(t, validateAdminStopRefusal(refused, endpoint))
	stop.RefusalCleanupState = invocationDiagnostic(refused.Status.Execution.CleanupState, 128)
	stop.RefusalFinalizerPresent = false
	for _, finalizer := range refused.Finalizers {
		if finalizer == api.FinalizerToolCall {
			stop.RefusalFinalizerPresent = true
		}
	}
	var refusalEvidence invocationEvidence
	require.NoError(t, persistInvocationStatus(refused, &refusalEvidence, func() error { stop.RefusalObservation = refusalEvidence.APIObservation; return h.persist() }))
	observed, err := native.AcceptanceObserveProcess(h.report.ControlVM.PID)
	require.NoError(t, err)
	require.Equal(t, h.report.ControlVM, observed)
	stop.ControlAlive = true
	h.assertPrivateCluster(t)
	stop.APIHealthy = true
	require.NoError(t, h.persist())
}
