package toolcall

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/artifactstore"
	"github.com/authzed/openagentprimitives/pkg/tools/exec"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// These boundary doubles block only on channels/contexts. The real reconciler,
// issuer, policy checks, signer and verifier remain in the exercised path.
type hydrationBlock struct {
	entered, release chan struct{}
	once             sync.Once
	ignoreCancel     bool
}

func newHydrationBlock() *hydrationBlock {
	return &hydrationBlock{entered: make(chan struct{}), release: make(chan struct{})}
}
func (b *hydrationBlock) wait(ctx context.Context) error {
	b.once.Do(func() { close(b.entered) })
	if b.ignoreCancel {
		<-b.release
		return ctx.Err()
	}
	select {
	case <-b.release:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

type hydrationLeaseStore struct {
	artifactstore.Store
	block *hydrationBlock
}

func (s *hydrationLeaseStore) Get(ctx context.Context, ref artifactstore.Ref) (io.ReadCloser, error) {
	rc, err := s.Store.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &hydrationLeaseReader{ReadCloser: rc, ctx: ctx, block: s.block}, nil
}

type hydrationLeaseReader struct {
	io.ReadCloser
	ctx   context.Context
	block *hydrationBlock
}

func (r *hydrationLeaseReader) Read(p []byte) (int, error) {
	if err := r.block.wait(r.ctx); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}

type hydrationRevoke struct {
	handle  sandboxkinds.Handle
	request sandboxkinds.RevocationRequest
}
type hydrationLeaseRuntime struct {
	*invocationRuntime
	input, output *hydrationBlock
	grants        chan executionlease.RenewalRequest
	revocations   chan hydrationRevoke
	mu2           sync.Mutex
	request       executionlease.RenewalRequest
}

func (r *hydrationLeaseRuntime) ExecutionChallenge(ctx context.Context, h sandboxkinds.Handle, s executionlease.Scope, d time.Time) (executionlease.RenewalRequest, error) {
	req, err := r.invocationRuntime.ExecutionChallenge(ctx, h, s, d)
	r.mu2.Lock()
	r.request = req
	r.mu2.Unlock()
	return req, err
}
func (r *hydrationLeaseRuntime) AcceptExecutionGrant(ctx context.Context, h sandboxkinds.Handle, g executionlease.Grant) error {
	if err := r.invocationRuntime.AcceptExecutionGrant(ctx, h, g); err != nil {
		return err
	}
	r.mu2.Lock()
	req := r.request
	r.mu2.Unlock()
	r.grants <- req
	return nil
}
func (r *hydrationLeaseRuntime) PutFile(ctx context.Context, h sandboxkinds.Handle, p string, v []byte) error {
	if r.input != nil {
		if err := r.input.wait(ctx); err != nil {
			return err
		}
	}
	return r.invocationRuntime.PutFile(ctx, h, p, v)
}
func (r *hydrationLeaseRuntime) GetFile(ctx context.Context, h sandboxkinds.Handle, p string) ([]byte, error) {
	if r.output != nil {
		if err := r.output.wait(ctx); err != nil {
			return nil, err
		}
	}
	return r.invocationRuntime.GetFile(ctx, h, p)
}
func (r *hydrationLeaseRuntime) Revoke(ctx context.Context, h sandboxkinds.Handle, req sandboxkinds.RevocationRequest) error {
	r.revocations <- hydrationRevoke{h, req}
	return r.invocationRuntime.Revoke(ctx, h, req)
}

type hydrationLeaseExecutor struct {
	exec.Executor
	dispatches atomic.Int32
	ctx        context.Context
}

func (e *hydrationLeaseExecutor) Exec(ctx context.Context, req exec.Request) (exec.Result, error) {
	e.dispatches.Add(1)
	return e.Executor.Exec(ctx, req)
}
func (e *hydrationLeaseExecutor) StreamExec(ctx context.Context, req exec.Request) (*exec.Stream, error) {
	e.dispatches.Add(1)
	e.ctx = ctx
	return e.Executor.(exec.StreamingExecutor).StreamExec(ctx, req)
}
func hydrationSignal[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3500 * time.Millisecond):
		t.Fatal("blocked operation did not produce required signal")
		var zero T
		return zero
	}
}
func hydrationSetup(t *testing.T, mode api.ToolCallMode, stage string) (*Reconciler, *api.ToolCall, *hydrationLeaseRuntime, *hydrationLeaseExecutor, *hydrationBlock) {
	t.Helper()
	r, tc, f := invocationPipelineFixture(t, mode)
	r.Client = &invocationResultStatusClient{Client: r.Client}
	b := newHydrationBlock()
	host := &hydrationLeaseRuntime{invocationRuntime: f, grants: make(chan executionlease.RenewalRequest, 32), revocations: make(chan hydrationRevoke, 32)}
	if stage == "read" {
		r.Store = &hydrationLeaseStore{Store: r.Store, block: b}
	} else {
		host.input = b
	}
	e := &hydrationLeaseExecutor{Executor: f.executor}
	f.executor = e
	r.Runtimes["invocation-test"] = host
	t.Cleanup(func() {
		select {
		case <-b.release:
		default:
			close(b.release)
		}
	})
	return r, tc, host, e, b
}
func hydrationStart(r *Reconciler, tc *api.ToolCall, ctx context.Context) <-chan error {
	ctx = log.IntoContext(ctx, logr.Discard())
	done := make(chan error, 1)
	go func() {
		_, err := r.reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
		done <- err
	}()
	return done
}
func hydrationFinish(t *testing.T, r *Reconciler, tc *api.ToolCall, done <-chan error) {
	t.Helper()
	require.NoError(t, hydrationSignal(t, done))
	if tc.Spec.Mode == api.ToolCallModeStream {
		require.Eventually(t, func() bool { return !r.Registry.Has(tc.Namespace, tc.Name) }, time.Second, 5*time.Millisecond)
	}
}

// Removing active renewal across either store reads or native writes makes
// these fail while the valid input is still pending, before any dispatch.
func TestHydrationLeaseRenewsBeforeDispatch(t *testing.T) {
	for _, mode := range []api.ToolCallMode{api.ToolCallModeSync, api.ToolCallModeStream} {
		for _, stage := range []string{"read", "put"} {
			t.Run(string(mode)+"/"+stage, func(t *testing.T) {
				r, tc, h, e, b := hydrationSetup(t, mode, stage)
				done := hydrationStart(r, tc, context.Background())
				hydrationSignal(t, b.entered)
				initial := hydrationSignal(t, h.grants)
				renewed := hydrationSignal(t, h.grants)
				require.Equal(t, initial.Scope, renewed.Scope)
				require.True(t, initial.AbsoluteExpiry.Equal(renewed.AbsoluteExpiry))
				require.Zero(t, e.dispatches.Load())
				close(b.release)
				hydrationFinish(t, r, tc, done)
				require.EqualValues(t, 1, e.dispatches.Load())
				h.mu.Lock()
				require.Equal(t, 1, h.physicalGuestCreates)
				h.mu.Unlock()
			})
		}
	}
}

// Authority withdrawal and held parents must cancel blocked I/O and revoke the
// original attempt without dispatching or preventing failure status persistence.
func TestHydrationLeaseFencesBlockedInput(t *testing.T) {
	for _, mode := range []api.ToolCallMode{api.ToolCallModeSync, api.ToolCallModeStream} {
		for _, failure := range []string{"denial", "hold", "absolute expiry", "identity mutation", "request cancellation"} {
			t.Run(string(mode)+"/"+failure, func(t *testing.T) {
				r, tc, h, e, b := hydrationSetup(t, mode, "put")
				var clock atomic.Int64
				clock.Store(time.Now().UnixNano())
				r.Now = func() time.Time { return time.Unix(0, clock.Load()) }
				if failure == "request cancellation" {
					b.ignoreCancel = true
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := hydrationStart(r, tc, ctx)
				hydrationSignal(t, b.entered)
				initial := hydrationSignal(t, h.grants)
				switch failure {
				case "denial":
					var install api.SandboxExecutionAuthority
					require.NoError(t, r.Client.Get(context.Background(), r.ExecutionAuthority, &install))
					install.Spec.Enabled = false
					require.NoError(t, r.Client.Update(context.Background(), &install))
				case "hold":
					hold := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "hydrate-hold", Namespace: tc.Namespace, UID: "hold-uid", CreationTimestamp: metav1.Now()}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Name: "parent", Namespace: tc.Namespace}}}
					require.NoError(t, r.Client.Create(context.Background(), hold))
				case "identity mutation":
					var changed api.ToolCall
					require.NoError(t, r.Client.Get(context.Background(), client.ObjectKeyFromObject(tc), &changed))
					changed.Status.Execution.AttemptID = "foreign-attempt"
					require.NoError(t, r.Client.Status().Update(context.Background(), &changed))
				case "absolute expiry":
					clock.Store(initial.AbsoluteExpiry.Add(time.Second).UnixNano())
				case "request cancellation":
					cancel()
				}
				revoked := hydrationSignal(t, h.revocations)
				require.Equal(t, initial.Scope.OwnerUID, string(revoked.request.OwnerUID))
				require.Equal(t, initial.Scope.AttemptID, revoked.request.AttemptID)
				require.Equal(t, sandboxkinds.Handle{Kind: "invocation-test", Ref: string(tc.UID) + "/" + initial.Scope.AttemptID}, revoked.handle)
				if failure == "request cancellation" {
					close(b.release)
				}
				err := hydrationSignal(t, done)
				if failure == "identity mutation" {
					// The concurrent immutable-status mutation also changed resourceVersion;
					// preserving that conflict prevents overwriting the foreign attempt.
					require.True(t, apierrors.IsConflict(err), "stale status must conflict: %v", err)
				} else if failure != "request cancellation" {
					require.NoError(t, err)
					var got api.ToolCall
					require.NoError(t, r.Client.Get(context.Background(), client.ObjectKeyFromObject(tc), &got))
					require.True(t, hasTrueCondition(&got, api.ToolCallConditionFailed))
				}
				require.Zero(t, e.dispatches.Load())
				select {
				case grant := <-h.grants:
					t.Fatalf("grant after fence: %v", grant.Scope)
				default:
				}
			})
		}
	}
}

// Request cancellation after stream ownership transfer must leave the one
// guard alive through blocked harvest, then stop it once the watcher retires.
func TestHydrationLeaseStreamOwnsGuardThroughHarvest(t *testing.T) {
	r, tc, h, e, b := hydrationSetup(t, api.ToolCallModeStream, "put")
	close(b.release)
	h.output = newHydrationBlock()
	defer func() {
		select {
		case <-h.output.release:
		default:
			close(h.output.release)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := hydrationStart(r, tc, ctx)
	require.NoError(t, hydrationSignal(t, done))
	hydrationSignal(t, h.output.entered)
	cancel()
	hydrationSignal(t, h.grants)
	hydrationSignal(t, h.grants)
	require.NoError(t, e.ctx.Err())
	close(h.output.release)
	require.Eventually(t, func() bool { return !r.Registry.Has(tc.Namespace, tc.Name) }, time.Second, 5*time.Millisecond)
	require.ErrorIs(t, e.ctx.Err(), context.Canceled)
	for len(h.grants) > 0 {
		<-h.grants
	}
	select {
	case <-h.grants:
		t.Fatal("guard renewed after watcher retired")
	case <-time.After(2200 * time.Millisecond):
	}
}

// Registry cancellation is an authoritative stop, rather than a benign guard
// retirement when a watcher has completed normally.
func TestHydrationLeaseRegistryCancellationRevokes(t *testing.T) {
	r, tc, h, e, b := hydrationSetup(t, api.ToolCallModeStream, "put")
	close(b.release)
	h.output = newHydrationBlock()
	defer func() {
		select {
		case <-h.output.release:
		default:
			close(h.output.release)
		}
	}()
	done := hydrationStart(r, tc, context.Background())
	require.NoError(t, hydrationSignal(t, done))
	hydrationSignal(t, h.output.entered)
	original := hydrationSignal(t, h.grants)
	r.Registry.CancelAndUnregister(tc.Namespace, tc.Name)
	revoked := hydrationSignal(t, h.revocations)
	require.Equal(t, original.Scope.AttemptID, revoked.request.AttemptID)
	require.ErrorIs(t, e.ctx.Err(), context.Canceled)
}

// Every early streaming return must retire its binding guard, even before an
// exec context or watcher exists to own cancellation.
func TestHydrationLeaseEarlyFailureRetiresGuard(t *testing.T) {
	for _, failure := range []string{"hydrate", "unsupported stream", "missing token"} {
		t.Run(failure, func(t *testing.T) {
			r, tc, resolved, _ := invocationFixture(t)
			tc.Spec.Mode = api.ToolCallModeStream
			require.NoError(t, r.Client.Update(context.Background(), tc))
			binding, err := r.resolveExecutionBinding(context.Background(), tc, resolved)
			require.NoError(t, err)
			defer binding.stop()
			switch failure {
			case "hydrate":
				tc.Spec.InputArtifacts = []api.InputArtifact{{Path: "input", ArtifactRef: "mem://missing"}}
			case "unsupported stream":
				binding.executor = struct{ exec.Executor }{binding.executor}
			case "missing token":
			}
			_, err = r.reconcileStreamingBound(context.Background(), tc, resolved, nil, binding)
			require.NoError(t, err)
			require.ErrorIs(t, binding.guardCtx.Err(), context.Canceled)
		})
	}
}
