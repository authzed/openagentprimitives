package toolcall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
	"github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	toolspecregistry "github.com/authzed/openagentprimitives/pkg/tools/toolspec/registry"
	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/toolkit"
)

const invocationPollInterval = 2 * time.Second
const (
	dispatchPending       = "pending"
	dispatchDispatched    = "dispatched"
	dispatchCompleted     = "completed"
	dispatchIndeterminate = "indeterminate"
)

// executionBinding is the sole sandbox identity used by a pipeline. In
// particular, native transfers must never look back at session.status.sandbox.
type executionBinding struct {
	runtime       sandboxkinds.Runtime
	handle        sandboxkinds.Handle
	executor      exec.Executor
	transferer    sandboxkinds.FileTransferer
	lifetime      api.SandboxLifetime
	guardCtx      context.Context
	stopGuard     context.CancelFunc
	cancelGuard   context.CancelCauseFunc
	detachRequest func() error
}

// operationContext preserves caller cancellation before stream ownership transfers,
// while also making every blocking pipeline operation observe guard denial.
func (b executionBinding) operationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if b.guardCtx == nil {
		return ctx, func() {}
	}
	operation, cancel := context.WithCancelCause(ctx)
	stopped := make(chan struct{})
	stop := context.AfterFunc(b.guardCtx, func() { defer close(stopped); cancel(context.Cause(b.guardCtx)) })
	return operation, func() {
		if !stop() {
			<-stopped
		}
		cancel(context.Canceled)
	}
}
func (b executionBinding) stop() {
	if b.stopGuard != nil {
		b.stopGuard()
	}
}

func invocationClass(sess *api.SpiceboxSession) bool {
	return sess.Status.ResolvedClass != nil && sess.Status.ResolvedClass.EffectiveExecutionLifetime() == api.SandboxLifetimeInvocation
}

func invocationAdmission(tc *api.ToolCall, sess *api.SpiceboxSession) error {
	if len(tc.Spec.Credentials) > 0 {
		return fmt.Errorf("Invocation lifetime forbids ToolCall credential descriptors")
	}
	if tc.Spec.PreDispatchSnapshot != nil {
		return fmt.Errorf("Invocation lifetime forbids snapshot requests")
	}
	if !invocationClass(sess) {
		return fmt.Errorf("invocation class is not resolved")
	}
	return nil
}

func (r *Reconciler) invocationRuntime(kind string) (sandboxkinds.Runtime, sandboxkinds.InvocationRuntime, error) {
	rt, ok := r.Runtimes.For(kind)
	if !ok {
		return nil, nil, fmt.Errorf("no runtime for invocation kind %q", kind)
	}
	if err := sandboxkinds.ValidateInvocationRuntime(rt); err != nil {
		return nil, nil, fmt.Errorf("runtime %q: %w", kind, err)
	}
	ir := rt.(sandboxkinds.InvocationRuntime)
	return rt, ir, nil
}

// invocationOwner checks the live UID, not only a creator-written name. A
// deleted/recreated AgentSession must never acquire an earlier session's attempt.
func (r *Reconciler) invocationOwner(ctx context.Context, tc *api.ToolCall) (types.UID, error) {
	var name string
	var uid types.UID
	for _, ref := range tc.OwnerReferences {
		if ref.Kind == "AgentSession" && ref.APIVersion == api.SchemeBuilder.GroupVersion.String() {
			name = ref.Name
			uid = ref.UID
			break
		}
	}
	if name == "" || uid == "" {
		return "", fmt.Errorf("invocation requires an AgentSession owner UID")
	}
	var parent api.AgentSession
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: tc.Namespace, Name: name}, &parent); err != nil {
		return "", fmt.Errorf("invocation parent: %w", err)
	}
	if parent.UID != uid || !parent.DeletionTimestamp.IsZero() {
		return "", fmt.Errorf("invocation parent UID changed or parent is deleting")
	}
	if tc.Status.Execution != nil && tc.Status.Execution.OwnerUID != uid {
		return "", fmt.Errorf("invocation attempt owner changed")
	}
	var holds api.SessionHoldList
	if err := r.reader().List(ctx, &holds, client.InNamespace(tc.Namespace)); err != nil {
		return "", fmt.Errorf("list invocation session holds: %w", err)
	}
	for _, hold := range holds.Items {
		if hold.Spec.SessionRef.Name == name && (hold.Spec.SessionRef.Namespace == "" || hold.Spec.SessionRef.Namespace == tc.Namespace) {
			fenced, err := executionlease.HoldFencesCall(ctx, r.reader(), &hold, tc.CreationTimestamp)
			if err != nil {
				return "", err
			}
			if !fenced {
				continue
			}
			return "", fmt.Errorf("invocation parent is held by SessionHold %s", hold.Name)
		}
	}
	return uid, nil
}

// invocationAuthority also checks the live bundle. Removing a bundle or
// changing its frozen provisioning policy terminates its outstanding attempt.
func (r *Reconciler) invocationAuthority(ctx context.Context, tc *api.ToolCall) error {
	uid, err := r.invocationOwner(ctx, tc)
	if err != nil {
		return err
	}
	var bundle api.SpiceboxSession
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: tc.Namespace, Name: tc.Spec.Session}, &bundle); err != nil {
		return fmt.Errorf("invocation bundle: %w", err)
	}
	if !bundle.DeletionTimestamp.IsZero() {
		return fmt.Errorf("invocation bundle is deleting")
	}
	if err := validateSessionBinding(tc, &bundle); err != nil {
		return err
	}
	if err := validateSessionOwnerUID(&bundle, bundle.Labels[agentSessionLabel], uid); err != nil {
		return err
	}
	if tc.Status.Execution != nil {
		if !invocationClass(&bundle) {
			return fmt.Errorf("invocation bundle lifetime changed")
		}
		resolved := &resolvedCall{session: &bundle}
		found := false
		for _, tool := range bundle.Status.ResolvedClass.Tools {
			if tool.Name == tc.Spec.Tool {
				resolved.tool = tool
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("invocation tool disappeared from frozen class")
		}
		if tc.Status.Toolspec != nil && tc.Status.Toolspec.AcceptedBy != "" {
			freshRegistry, err := toolspecregistry.NewWithBuiltins(r.reader())
			if err != nil {
				return err
			}
			checker := *r
			checker.ToolkitRegistry = freshRegistry
			accepted, _, err := checker.validateToolspec(ctx, tc, &bundle, resolved)
			if err != nil {
				return fmt.Errorf("revalidate invocation policy: %w", err)
			}
			if accepted == "" {
				return fmt.Errorf("invocation policy no longer accepts the call")
			}
		}
		_, digest, err := invocationIntent(tc, resolved)
		if err != nil {
			return err
		}
		if digest != tc.Status.Execution.PolicyDigest {
			return fmt.Errorf("invocation bundle or call policy changed")
		}
	}
	return nil
}

func (r *Reconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// Hash effective execution/safety intent and stable toolchain resolution.
// Volatile controller observations and resourceVersion are intentionally absent. A changed request is refused before
// any provider call, while retries use byte-identical backend-neutral intent.
func invocationIntent(tc *api.ToolCall, resolved *resolvedCall) (sandboxkinds.EnsureRequest, string, error) {
	sess := resolved.session
	frozen := &api.SpiceboxSession{ObjectMeta: metav1.ObjectMeta{Name: sess.Name, Namespace: sess.Namespace, UID: sess.UID}, Spec: *sess.Spec.DeepCopy()}
	stableStatus := sess.Status.DeepCopy()
	frozen.Status.ResolvedToolchains = stableStatus.ResolvedToolchains
	frozen.Status.ToolchainSetDigest = stableStatus.ToolchainSetDigest
	class := *sess.Status.ResolvedClass.DeepCopy()
	req := sandboxkinds.EnsureRequest{Session: frozen, Class: class, Config: class.Sandbox.Config}
	data, err := json.Marshal(struct {
		Request            sandboxkinds.EnsureRequest
		Call               api.ToolCallSpec
		Tool               api.SpiceboxTool
		Toolkit            *toolkit.Toolkit
		AcceptedPolicyName string
		AcceptedPolicy     *api.SpiceboxToolspecSpec
	}{Request: req, Call: tc.Spec, Tool: resolved.tool, Toolkit: resolved.toolkit, AcceptedPolicyName: resolved.acceptedPolicyName, AcceptedPolicy: resolved.acceptedPolicy})
	if err != nil {
		return req, "", err
	}
	sum := sha256.Sum256(data)
	return req, hex.EncodeToString(sum[:]), nil
}
func invocationDuration(tc *api.ToolCall) time.Duration {
	if tc.Spec.Mode == api.ToolCallModeInteractive {
		if tc.Spec.MaxDuration.Duration > 0 {
			return tc.Spec.MaxDuration.Duration
		}
		return interactiveSafetyCeiling
	}
	if tc.Spec.Timeout.Duration > 0 {
		return tc.Spec.Timeout.Duration
	}
	return time.Minute
}
func invocationIdentity(tc *api.ToolCall) sandboxkinds.InvocationIdentity {
	e := tc.Status.Execution
	return sandboxkinds.InvocationIdentity{ToolCallUID: tc.UID, OwnerUID: e.OwnerUID, AttemptID: e.AttemptID, PolicyDigest: e.PolicyDigest}
}

func (r *Reconciler) resolveExecutionBinding(ctx context.Context, tc *api.ToolCall, resolved *resolvedCall) (executionBinding, error) {
	sess := resolved.session
	if !invocationClass(sess) {
		if tc.Status.Execution != nil {
			return executionBinding{}, fmt.Errorf("invocation lifetime changed")
		}
		return r.sessionExecutionBinding(sess)
	}
	if err := validateSessionBinding(tc, sess); err != nil {
		return executionBinding{}, err
	}
	if err := invocationAdmission(tc, sess); err != nil {
		return executionBinding{}, err
	}
	owner, err := r.invocationOwner(ctx, tc)
	if err != nil {
		return executionBinding{}, err
	}
	if err := validateSessionOwnerUID(sess, sess.Labels[agentSessionLabel], owner); err != nil {
		return executionBinding{}, err
	}
	req, digest, err := invocationIntent(tc, resolved)
	if err != nil {
		return executionBinding{}, err
	}
	kind := req.Class.Sandbox.ResolvedKind()
	rt, ir, err := r.invocationRuntime(kind)
	if err != nil {
		return executionBinding{}, err
	}
	if r.ExecutionSigner == nil || r.ExecutionAuthority.Name == "" || r.APIReader == nil {
		return executionBinding{}, fmt.Errorf("invocation execution authority is not configured")
	}
	authority := &executionlease.KubernetesAuthority{Client: r.Client, Reader: r.APIReader, Installation: r.ExecutionAuthority}
	installation, err := authority.ObserveInstallation(ctx)
	if err != nil {
		return executionBinding{}, err
	}
	if !installation.Status.Enabled {
		return executionBinding{}, fmt.Errorf("invocation installation disabled")
	}
	e := tc.Status.Execution
	if e != nil && (e.InstallationID != installation.Spec.InstallationID || e.ExecutionAuthorityUID != installation.UID || e.AuthorityGeneration != installation.Status.AuthorityGeneration) {
		return executionBinding{}, fmt.Errorf("invocation installation identity changed")
	}
	if e == nil {
		e = &api.InvocationExecutionStatus{AuthorityGeneration: installation.Status.AuthorityGeneration, InstallationID: installation.Spec.InstallationID, ExecutionAuthorityUID: installation.UID, SandboxKind: kind, AttemptID: uuid.NewString(), OwnerUID: owner, PolicyDigest: digest, AbsoluteDeadline: metav1.NewTime(r.now().Add(invocationDuration(tc)).Truncate(time.Second)), DispatchState: dispatchPending}
		tc.Status.Execution = e
	} else if e.SandboxKind != kind || e.OwnerUID != owner || e.PolicyDigest != digest {
		return executionBinding{}, fmt.Errorf("invocation attempt parameters changed")
	}
	request := sandboxkinds.InvocationRequest{EnsureRequest: req, ToolCallUID: tc.UID, OwnerUID: owner, AttemptID: e.AttemptID, PolicyDigest: e.PolicyDigest, AbsoluteDeadline: e.AbsoluteDeadline.Time}
	if err := request.Validate(); err != nil {
		return executionBinding{}, err
	}
	if e.StopRequestedAt != nil || e.RevocationState != "" || e.CleanupCompletedAt != nil || e.DispatchState != dispatchPending {
		return executionBinding{}, fmt.Errorf("invocation attempt is fenced or already dispatched")
	}
	if !r.now().Before(e.AbsoluteDeadline.Time) {
		return executionBinding{}, fmt.Errorf("invocation absolute deadline expired")
	}
	// Persist attempt intent strictly before even reserving a provider handle.
	if err := r.persistInvocationStatus(ctx, tc); err != nil {
		return executionBinding{}, err
	}
	h, err := ir.RecoverInvocation(ctx, invocationIdentity(tc))
	if err != nil {
		return executionBinding{}, err
	}
	if h.Kind != kind || h.Ref == "" || h.Prewarmed {
		return executionBinding{}, fmt.Errorf("invocation runtime returned an invalid logical handle")
	}
	if e.Sandbox != nil && sandboxkinds.HandleFromStatus(e.Sandbox) != h {
		return executionBinding{}, fmt.Errorf("invocation logical handle changed")
	}
	tc.Status.Execution.Sandbox = h.ToStatus()
	if err := r.persistInvocationStatus(ctx, tc); err != nil {
		return executionBinding{}, err
	}
	if err := r.renewExecutionLease(ctx, tc, rt, h); err != nil {
		return executionBinding{}, err
	}
	// One guard owns provisioning, hydration, dispatch, exec and harvest. A
	// streaming guard becomes independent of the request only at watcher handoff.
	parent := ctx
	if tc.Spec.Mode == api.ToolCallModeStream || tc.Spec.Mode == api.ToolCallModeInteractive {
		parent = context.Background()
	}
	guardParent, cancelParent := context.WithCancelCause(parent)
	requestStopped := make(chan struct{})
	stopRequest := context.AfterFunc(ctx, func() { defer close(requestStopped); cancelParent(context.Cause(ctx)) })
	var detachOnce sync.Once
	var detachErr error
	detachRequest := func() error {
		detachOnce.Do(func() {
			if !stopRequest() {
				<-requestStopped
			}
			if err := ctx.Err(); err != nil {
				cancelParent(context.Cause(ctx))
				detachErr = err
			}
		})
		return detachErr
	}
	guardCtx, stop := r.guardInvocation(guardParent, tc, rt, h)
	binding := executionBinding{runtime: rt, handle: h, transferer: rt.(sandboxkinds.FileTransferer), lifetime: api.SandboxLifetimeInvocation, guardCtx: guardCtx, cancelGuard: cancelParent, detachRequest: detachRequest}
	binding.stopGuard = func() { _ = detachRequest(); stop(); cancelParent(context.Canceled) }
	transferred := false
	defer func() {
		if !transferred {
			binding.stop()
		}
	}()
	bootCtx, finishBoot := binding.operationContext(ctx)
	defer finishBoot()
	actual, err := ir.EnsureInvocation(bootCtx, request)
	if err != nil {
		return executionBinding{}, err
	}
	if actual != h {
		return executionBinding{}, fmt.Errorf("invocation provisioning changed logical handle")
	}
	st, err := rt.Status(bootCtx, h)
	if err != nil {
		return executionBinding{}, err
	}
	if st.Invocation != nil && (st.Invocation.RevokedAt != nil || st.Invocation.TerminatedAt != nil || st.Invocation.CleanupCompletedAt != nil) {
		return executionBinding{}, fmt.Errorf("invocation attempt was terminated or revoked")
	}
	if st.Phase == sandboxkinds.PhasePending {
		return executionBinding{}, sandboxkinds.ErrPreconditionPending
	}
	if st.Phase != sandboxkinds.PhaseReady {
		return executionBinding{}, fmt.Errorf("invocation sandbox is %s: %s", st.Phase, st.Message)
	}
	executor, err := rt.Executor(h)
	if err != nil {
		return executionBinding{}, err
	}
	binding.executor = executor
	transferred = true
	return binding, nil
}

// guardInvocation keeps authority checks alive even while provisioning/I/O/exec is
// blocking this controller's worker. Runtime revocation is a durable fence;
// cancellation alone is not treated as host termination or cleanup evidence.
func (r *Reconciler) guardInvocation(ctx context.Context, tc *api.ToolCall, rt sandboxkinds.Runtime, h sandboxkinds.Handle) (context.Context, context.CancelFunc) {
	bounded, finishDeadline := context.WithDeadline(ctx, tc.Status.Execution.AbsoluteDeadline.Time)
	guarded, cancel := context.WithCancelCause(bounded)
	handoff := errors.New("invocation guard handed off")
	stopped := make(chan struct{})
	frozen := tc.DeepCopy()
	go func() {
		revoke := func(err error) {
			revokeCtx, finish := context.WithTimeout(context.Background(), 5*time.Second)
			e := frozen.Status.Execution
			if rerr := rt.(sandboxkinds.RevocableRuntime).Revoke(revokeCtx, h, sandboxkinds.RevocationRequest{OwnerUID: e.OwnerUID, AttemptID: e.AttemptID, AuthorityGeneration: uint64(e.AuthorityGeneration) + 1, Reason: err.Error()}); rerr != nil {
				log.FromContext(ctx).Error(rerr, "revoke invocation after authority check", "toolcall", frozen.Name)
			}
			finish()
			cancel(err)
			finishDeadline()
		}
		ticker := time.NewTicker(invocationPollInterval)
		defer ticker.Stop()
		defer close(stopped)
		for {
			select {
			case <-guarded.Done():
				if cause := context.Cause(guarded); cause != handoff {
					revoke(cause)
				}
				return
			case <-ticker.C:
			}
			checkCtx, done := context.WithTimeout(guarded, invocationPollInterval)
			var fresh api.ToolCall
			var err error
			if !r.now().Before(frozen.Status.Execution.AbsoluteDeadline.Time) {
				err = fmt.Errorf("invocation absolute deadline expired")
			} else {
				err = r.reader().Get(checkCtx, client.ObjectKeyFromObject(frozen), &fresh)
			}
			if err == nil && (fresh.Status.Execution == nil || invocationIdentity(&fresh) != invocationIdentity(frozen) || !fresh.Status.Execution.AbsoluteDeadline.Equal(&frozen.Status.Execution.AbsoluteDeadline) || fresh.Status.Execution.InstallationID != frozen.Status.Execution.InstallationID || fresh.Status.Execution.ExecutionAuthorityUID != frozen.Status.Execution.ExecutionAuthorityUID || fresh.Status.Execution.AuthorityGeneration != frozen.Status.Execution.AuthorityGeneration || fresh.Status.Execution.SandboxKind != frozen.Status.Execution.SandboxKind || fresh.Status.Execution.Sandbox == nil || sandboxkinds.HandleFromStatus(fresh.Status.Execution.Sandbox) != h) {
				err = fmt.Errorf("invocation immutable attempt changed")
			}

			if err == nil && (fresh.UID != frozen.UID || !fresh.DeletionTimestamp.IsZero() || fresh.TerminalCondition() != "") {
				err = fmt.Errorf("invocation call ended or is deleting")
			}
			if err == nil {
				err = r.renewExecutionLease(checkCtx, &fresh, rt, h)
			}
			done()

			if err != nil {
				// Retiring a guard can cancel its last host renewal. Only that
				// pure cancellation caused by intentional retirement is benign;
				// authority denials (including joined errors) and parent cancellation revoke.
				if context.Cause(guarded) == handoff && pureContextCancellation(err) {
					return
				}
				revoke(err)
				return
			}
		}
	}()
	return guarded, func() { cancel(handoff); finishDeadline(); <-stopped }
}

// Only a single-cause cancellation chain can be attributed to a handoff. A
// joined denial must never be hidden just because it also contains cancellation.
func pureContextCancellation(err error) bool {
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	return err == context.Canceled
}

// Cleanup uses only durable attempt identity and never EnsureInvocation. A
// recovered handle can be fenced before a delayed provisioning call returns.
func (r *Reconciler) reconcileInvocationCleanup(ctx context.Context, tc *api.ToolCall, reason string) (bool, error) {
	e := tc.Status.Execution
	if e == nil {
		return true, nil
	}
	if e.CleanupCompletedAt != nil && e.TerminatedAt != nil {
		return true, nil
	}
	// Execution-only capabilities must not prevent reaping an existing attempt.
	rt, ok := r.Runtimes.For(e.SandboxKind)
	if !ok {
		return false, fmt.Errorf("no runtime for invocation kind %q", e.SandboxKind)
	}
	revocable, ok := rt.(sandboxkinds.RevocableRuntime)
	if !ok {
		return false, fmt.Errorf("invocation cleanup requires durable revocation")
	}
	var err error
	if e.StopRequestedAt == nil {
		now := metav1.NewTime(r.now())
		e.StopRequestedAt = &now
		e.RevocationState = "requested"
		e.CleanupState = "pending"
	}
	if err := r.persistInvocationStatus(ctx, tc); err != nil {
		return false, err
	}
	e = tc.Status.Execution
	h := sandboxkinds.HandleFromStatus(e.Sandbox)
	if e.Sandbox == nil {
		ir, ok := rt.(sandboxkinds.InvocationRuntime)
		if !ok {
			return false, fmt.Errorf("invocation cleanup requires identity recovery for a lost handle")
		}
		h, err = ir.RecoverInvocation(ctx, invocationIdentity(tc))
		if err != nil {
			return false, err
		}
		if h.Kind != e.SandboxKind || h.Ref == "" || h.Prewarmed {
			return false, fmt.Errorf("invocation recovery returned invalid logical handle")
		}
		e.Sandbox = h.ToStatus()
		if err := r.persistInvocationStatus(ctx, tc); err != nil {
			return false, err
		}
		e = tc.Status.Execution
	}
	if err := revocable.Revoke(ctx, h, sandboxkinds.RevocationRequest{OwnerUID: e.OwnerUID, AttemptID: e.AttemptID, AuthorityGeneration: uint64(e.AuthorityGeneration) + 1, Reason: reason}); err != nil {
		return false, err
	}
	e.RevocationState = "acknowledged"
	teardownErr := rt.Teardown(ctx, h)
	st, statusErr := rt.Status(ctx, h)
	if statusErr != nil {
		return false, errors.Join(teardownErr, statusErr)
	}
	e.CleanupState = "pending"
	if o := st.Invocation; o != nil {
		if o.RevokedAt != nil {
			stamp := metav1.NewTime(*o.RevokedAt)
			e.RevokedAt = &stamp
			conditions.SetTrue(tc, &tc.Status.Conditions, api.ToolCallConditionExecutionRevoked, "HostConfirmed")
		}
		if o.TerminatedAt != nil {
			stamp := metav1.NewTime(*o.TerminatedAt)
			e.TerminatedAt = &stamp
			conditions.SetTrue(tc, &tc.Status.Conditions, api.ToolCallConditionExecutionTerminated, "HostConfirmed")
		}
		if o.CleanupCompletedAt != nil && o.TerminatedAt != nil && o.CleanupError == "" {
			stamp := metav1.NewTime(*o.CleanupCompletedAt)
			e.CleanupCompletedAt = &stamp
			e.CleanupState = "complete"
			conditions.SetTrue(tc, &tc.Status.Conditions, api.ToolCallConditionExecutionCleanupComplete, "HostConfirmed")
		}
		if o.CleanupError != "" {
			e.CleanupState = "uncertain"
			conditions.SetFalse(tc, &tc.Status.Conditions, api.ToolCallConditionExecutionCleanupComplete, "CleanupUncertain", o.CleanupError)
		}
	}
	done := e.TerminatedAt != nil && e.CleanupCompletedAt != nil
	if !done && e.CleanupState != "uncertain" {
		conditions.SetFalse(tc, &tc.Status.Conditions, api.ToolCallConditionExecutionCleanupComplete, "CleanupPending", "waiting for host-confirmed termination and destruction")
	}
	if err := r.persistInvocationStatus(ctx, tc); err != nil {
		return false, errors.Join(teardownErr, err)
	}
	return done, teardownErr
}

// reconcileInvocationState runs before deletion and terminal early returns.
func (r *Reconciler) reconcileInvocationState(ctx context.Context, tc *api.ToolCall) (bool, ctrl.Result, error) {
	e := tc.Status.Execution
	if e == nil {
		return false, ctrl.Result{}, nil
	}
	reason := ""
	switch {
	case !tc.DeletionTimestamp.IsZero():
		reason = "ToolCall deleting"
	case tc.TerminalCondition() != "":
		reason = "ToolCall terminal"
	case e.StopRequestedAt != nil:
		reason = "invocation already stopped"
	case !r.now().Before(e.AbsoluteDeadline.Time):
		reason = "invocation absolute deadline expired"
	case e.DispatchState == dispatchCompleted:
		reason = "process completed"
	case e.DispatchState == dispatchIndeterminate:
		reason = "dispatch result indeterminate"
	}
	if reason == "" {
		if err := r.invocationAuthority(ctx, tc); err != nil {
			reason = err.Error()
		}
	}
	if reason == "" && e.DispatchState == dispatchDispatched {
		if r.Registry == nil || !r.Registry.Has(tc.Namespace, tc.Name) {
			e.DispatchState = dispatchIndeterminate
			reason = "operator lost dispatch result; command will not be replayed"
		}
	}
	if reason == "" {
		return false, ctrl.Result{}, nil
	}
	if e.DispatchState != dispatchCompleted && tc.TerminalCondition() == "" {
		conditions.SetFalse(tc, &tc.Status.Conditions, api.ToolCallConditionRunning, "InvocationStopped", reason)
		if !tc.DeletionTimestamp.IsZero() {
			conditions.Set(tc, &tc.Status.Conditions, metav1.Condition{Type: api.ToolCallConditionCanceled, Status: metav1.ConditionTrue, Reason: api.ReasonUserDelete, Message: reason})
		} else {
			r.setFailed(tc, "InvocationStopped", reason)
		}
		now := metav1.NewTime(r.now())
		tc.Status.FinishedAt = &now
	}
	done, err := r.reconcileInvocationCleanup(ctx, tc, reason)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	if !done {
		return true, ctrl.Result{RequeueAfter: invocationPollInterval}, nil
	}
	if e.DispatchState == dispatchCompleted && tc.TerminalCondition() == "" && tc.Status.ExitCode != nil {
		if *tc.Status.ExitCode == 0 {
			r.setSucceeded(tc)
		} else {
			r.setFailed(tc, api.ReasonNonZeroExit, fmt.Sprintf("exit code %d", *tc.Status.ExitCode))
		}
		if err := r.persistInvocationStatus(ctx, tc); err != nil {
			return true, ctrl.Result{}, err
		}
	}
	// Cleanup is complete: allow the main path to retire the terminal call
	// atomically with finalizer removal, or finish a pending deletion.
	return false, ctrl.Result{}, nil
}

func (r *Reconciler) markInvocationDispatched(ctx context.Context, tc *api.ToolCall) error {
	if tc.Status.Execution == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !r.now().Before(tc.Status.Execution.AbsoluteDeadline.Time) {
		return fmt.Errorf("invocation absolute deadline expired")
	}
	if tc.Status.Execution.DispatchState != dispatchPending {
		return fmt.Errorf("invocation dispatch already attempted")
	}
	if err := r.invocationAuthority(ctx, tc); err != nil {
		return err
	}
	tc.Status.Execution.DispatchState = dispatchDispatched
	return r.persistInvocationStatus(ctx, tc)
}

// persistInvocationStatus writes only changed observations. Unconditional status
// updates enqueue this controller again immediately and defeat bounded polling.
// Keep the original resourceVersion on writes: a concurrent process result or
// deletion must conflict rather than being overwritten by cleanup observations.
func (r *Reconciler) persistInvocationStatus(ctx context.Context, tc *api.ToolCall) error {
	var stored api.ToolCall
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(tc), &stored); err != nil {
		return err
	}
	if stored.UID != tc.UID {
		return fmt.Errorf("ToolCall UID changed while persisting invocation status")
	}
	if equality.Semantic.DeepEqual(stored.Status, tc.Status) {
		return nil
	}
	return r.Client.Status().Update(ctx, tc)
}
