//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions"
	authorityctrl "github.com/authzed/openagentprimitives/pkg/controllers/sandboxexecutionauthority"
	"github.com/authzed/openagentprimitives/pkg/controllers/sessionhold"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/authz"
)

// namedTool is the minimum partitionHeldTools reads: a name.
type namedTool struct{ name string }

func (n *namedTool) Name() string                                  { return n.name }
func (n *namedTool) Kind() tool.Kind                               { return tool.KindMCP }
func (n *namedTool) Description() string                           { return "held-tools test tool" }
func (n *namedTool) InputSchema() json.RawMessage                  { return json.RawMessage(`{"type":"object"}`) }
func (n *namedTool) Permission() authz.Permission                  { return authz.Permission{} }
func (n *namedTool) PermissionVariants() []authz.PermissionVariant { return nil }
func (n *namedTool) Execute(context.Context, json.RawMessage, *tool.SessionContext) (tool.Result, error) {
	return tool.Result{}, nil
}

func toolsNamed(names ...string) []tool.Tool {
	out := make([]tool.Tool, 0, len(names))
	for _, n := range names {
		out = append(out, &namedTool{name: n})
	}
	return out
}

func namesOf(tools []tool.Tool) []string {
	if tools == nil {
		return nil
	}
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name())
	}
	return out
}

func TestPartitionHeldTools(t *testing.T) {
	cases := []struct {
		name     string
		all      []string
		hold     []string
		wantKept []string
		wantHeld []string
	}{
		{
			name:     "no hold list: every scenario but a replay is untouched",
			all:      []string{"a", "b"},
			hold:     nil,
			wantKept: []string{"a", "b"},
			wantHeld: nil,
		},
		{
			name:     "held tools come out, in the order they were in",
			all:      []string{"a", "box_read", "b", "box_write"},
			hold:     []string{"box_write", "box_read"},
			wantKept: []string{"a", "b"},
			wantHeld: []string{"box_read", "box_write"},
		},
		{
			name:     "a hold name matching nothing holds nothing back",
			all:      []string{"a", "b"},
			hold:     []string{"never_composed"},
			wantKept: []string{"a", "b"},
			wantHeld: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, held := partitionHeldTools(toolsNamed(tc.all...), tc.hold)
			assert.Equal(t, tc.wantKept, namesOf(kept),
				"LLM-facing order is part of what a replay reproduces")
			assert.Equal(t, tc.wantHeld, namesOf(held))
		})
	}
}

func fixtureSessionHold(t *testing.T, f *desktopCallFixture) *api.SessionHold {
	t.Helper()
	ctx := context.Background()
	h := &api.SessionHold{ObjectMeta: metav1.ObjectMeta{Name: "emergency-stop", Namespace: f.owner.Namespace}, Spec: api.SessionHoldSpec{SessionRef: api.NamespacedRef{Namespace: f.owner.Namespace, Name: f.owner.Name}, Reason: "synthetic administrative stop", Source: "manual"}}
	require.NoError(t, f.r.Client.Create(ctx, h))
	h.Status.Phase = api.SessionHoldPhaseActive
	h.Status.InteractionRef = "fixture-card"
	require.NoError(t, f.r.Client.Status().Update(ctx, h))
	return h
}
func fixtureReleaseHold(t *testing.T, f *desktopCallFixture, h *api.SessionHold) {
	t.Helper()
	ctx := context.Background()
	decision := &sessionhold.Reconciler{Client: f.r.Client, Memory: memory.NewLocal(inmem.NewBackend())}
	outcome, err := decision.Decide(ctx, channelinteractions.Decision{Session: channelevents.SessionRef{Namespace: f.owner.Namespace, Name: f.owner.Name}, Payload: channelevents.InteractionDecisionPayload{RequestRef: "fixture-card", ActionID: "approve", Decider: channelevents.ExternalIdentity{Kind: "slack", ExternalID: "synthetic-owner", Email: "synthetic@example.com"}}})
	require.NoError(t, err)
	assert.Equal(t, channelevents.OutcomeApproved, outcome.Result)
	require.NoError(t, f.r.Client.Get(ctx, client.ObjectKeyFromObject(h), h))
	require.Empty(t, h.Status.ReleaseWitnessUID)
	fenced, err := executionlease.HoldFencesCall(ctx, f.r.Client, h, metav1.NewTime(time.Now().Add(time.Hour)))
	require.NoError(t, err)
	require.True(t, fenced, "release decision alone cannot authorize")
	_, err = decision.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(h)})
	require.NoError(t, err)
	require.NoError(t, f.r.Client.Get(ctx, client.ObjectKeyFromObject(h), h))
	require.NotEmpty(t, h.Status.ReleaseWitnessUID)
	require.Eventually(t, func() bool { return time.Now().Unix() > h.Status.ReleasedAt.Unix() }, 2*time.Second, 20*time.Millisecond, "API timestamp equality must conservatively fence")
}

// The physical provider is synthetic, but every stop reaches it through the
// real controller/authority, authenticated bridge and broker/supervisor path.
func TestDesktopVMAdministrativeStopAtInvocationBoundaries(t *testing.T) {
	for _, boundary := range []string{"queue", "boot", "hydrate", "execute", "harvest"} {
		t.Run(boundary, func(t *testing.T) {
			f := newDesktopCallFixture(t)
			ctx := context.Background()
			entered, release, confirmed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce, confirmOnce, hookOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }); confirmOnce.Do(func() { close(confirmed) }) }
			t.Cleanup(unblock)
			f.host.Confirm = confirmed
			f.host.Before = func(at string) {
				if at == boundary {
					hookOnce.Do(func() { close(entered); <-release })
				}
			}
			tc := f.createCall(t, "held-invocation")
			f.reconcile(t, tc)
			finished := make(chan error, 1)
			go func() {
				_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
				finished <- err
			}()
			select {
			case <-entered:
			case <-time.After(8 * time.Second):
				t.Fatal("did not reach " + boundary)
			}
			require.NoError(t, f.r.Client.Get(ctx, client.ObjectKeyFromObject(tc), tc))
			require.NotNil(t, tc.Status.Execution)
			require.NotNil(t, tc.Status.Execution.Sandbox)
			oldHandle := sandboxkinds.HandleFromStatus(tc.Status.Execution.Sandbox)
			hold := fixtureSessionHold(t, f)
			pending, err := authorityctrl.FenceSession(ctx, f.r.Client, f.r.Client, f.owner, []api.SessionHold{*hold})
			require.NoError(t, err)
			assert.True(t, pending)
			// A host kill request is not physical termination proof. Keep Wait blocked
			// while the stop independently reaches the fake physical provider.
			require.Eventually(t, func() bool {
				f.host.mu.Lock()
				defer f.host.mu.Unlock()
				for _, w := range f.host.workers {
					select {
					case <-w.stopped:
						return true
					default:
					}
				}
				return false
			}, 12*time.Second, 20*time.Millisecond)
			observed, err := f.host.Runtime.Status(ctx, oldHandle)
			require.NoError(t, err)
			require.NotNil(t, observed.Invocation)
			assert.Nil(t, observed.Invocation.TerminatedAt)
			pending, err = authorityctrl.FenceSession(ctx, f.r.Client, f.r.Client, f.owner, []api.SessionHold{*hold})
			require.NoError(t, err)
			assert.True(t, pending, "containment cannot succeed before Wait proves physical absence")
			unblock()
			select {
			case err := <-finished:
				if err != nil {
					t.Logf("interrupted invocation reconciliation: %v", err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("blocked reconcile did not finish")
			}
			for i := 0; i < 8; i++ {
				f.reconcile(t, tc)
				if tc.Status.Execution.CleanupCompletedAt != nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			require.NotNil(t, tc.Status.Execution.TerminatedAt)
			require.NotNil(t, tc.Status.Execution.CleanupCompletedAt)
			oldRef := tc.Status.Execution.Sandbox.Ref
			fixtureReleaseHold(t, f, hold)
			f.reconcile(t, tc)
			assert.Equal(t, oldRef, tc.Status.Execution.Sandbox.Ref)
			assert.Empty(t, tc.Status.OutputArtifacts, "a hold cannot complete artifact delivery across the blocked boundary")
			next := f.createCall(t, "post-release-invocation")
			for i := 0; i < 8 && !hasDesktopCondition(next, api.ToolCallConditionSucceeded) && !hasDesktopCondition(next, api.ToolCallConditionFailed); i++ {
				f.reconcile(t, next)
				time.Sleep(20 * time.Millisecond)
			}
			require.True(t, hasDesktopCondition(next, api.ToolCallConditionSucceeded), "new post-release attempt failed: %+v", next.Status)
			assert.NotEqual(t, oldRef, next.Status.Execution.Sandbox.Ref)
		})
	}
}

func TestDesktopVMCleanupUncertaintyClosesAdmission(t *testing.T) {
	f := newDesktopCallFixture(t)
	ctx := context.Background()
	tc := f.createCall(t, "uncertain-invocation")
	f.reconcile(t, tc)
	f.host.SetCleanupError(fmt.Errorf("synthetic owned storage uncertainty"))
	// Execution succeeds, but its outcome cannot be reported successful before
	// teardown. Failed cleanup is recorded separately and keeps admission closed.
	_, cleanupErr := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
	require.ErrorContains(t, cleanupErr, "synthetic owned storage uncertainty")
	require.NoError(t, f.r.Client.Get(ctx, client.ObjectKeyFromObject(tc), tc))
	require.NotNil(t, tc.Status.Execution)
	assert.NotNil(t, tc.Status.Execution.TerminatedAt)
	assert.Nil(t, tc.Status.Execution.CleanupCompletedAt)
	assert.Equal(t, "uncertain", tc.Status.Execution.CleanupState)
	next := f.createCall(t, "must-not-admit")
	for i := 0; i < 3; i++ {
		if _, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(next)}); err != nil {
			t.Logf("closed-admission reconciliation: %v", err)
		}
	}
	require.NoError(t, f.r.Client.Get(ctx, client.ObjectKeyFromObject(next), next))
	assert.False(t, hasDesktopCondition(next, api.ToolCallConditionSucceeded))
	f.host.SetCleanupError(nil)
	for i := 0; i < 5 && tc.Status.Execution.CleanupCompletedAt == nil; i++ {
		f.reconcile(t, tc)
	}
	require.NotNil(t, tc.Status.Execution.CleanupCompletedAt)
}

func otherDesktopOwner(t *testing.T, f *desktopCallFixture) *desktopCallFixture {
	t.Helper()
	ctx := context.Background()
	owner := f.owner.DeepCopy()
	owner.Name = "unrelated-owner"
	owner.UID = ""
	owner.ResourceVersion = ""
	owner.CreationTimestamp = metav1.Time{}
	owner.Status = api.AgentSessionStatus{}
	require.NoError(t, f.r.Client.Create(ctx, owner))
	bundle := f.bundle.DeepCopy()
	status := bundle.Status
	bundle.Name = "unrelated-bundle"
	bundle.UID = ""
	bundle.ResourceVersion = ""
	bundle.CreationTimestamp = metav1.Time{}
	bundle.Status = api.SpiceboxSessionStatus{}
	bundle.Labels["agentprimitives.authzed.com/agentsession"] = owner.Name
	bundle.OwnerReferences[0].Name = owner.Name
	bundle.OwnerReferences[0].UID = owner.UID
	require.NoError(t, f.r.Client.Create(ctx, bundle))
	bundle.Status = status
	require.NoError(t, f.r.Client.Status().Update(ctx, bundle))
	return &desktopCallFixture{r: f.r, host: f.host, owner: owner, bundle: bundle}
}

func TestDesktopVMHoldScopeAndInstallationDisable(t *testing.T) {
	for _, disable := range []bool{false, true} {
		t.Run(fmt.Sprintf("installation-disable=%t", disable), func(t *testing.T) {
			f := newDesktopCallFixture(t)
			other := otherDesktopOwner(t, f)
			ctx := context.Background()
			entered, release := make(chan struct{}), make(chan struct{})
			var hook, unblock sync.Once
			t.Cleanup(func() { unblock.Do(func() { close(release) }) })
			f.host.Before = func(at string) {
				if at == "execute" {
					hook.Do(func() { close(entered); <-release })
				}
			}
			first := f.createCall(t, "active-owner-call")
			f.reconcile(t, first)
			done := make(chan error, 1)
			go func() {
				_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(first)})
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(8 * time.Second):
				t.Fatal("active execution not reached")
			}
			second := other.createCall(t, "unrelated-queued-call")
			other.reconcile(t, second)
			queuedDone := make(chan error, 1)
			queueCtx, queueCancel := context.WithTimeout(ctx, 25*time.Second)
			defer queueCancel()
			go func() {
				_, err := other.r.Reconcile(queueCtx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(second)})
				queuedDone <- err
			}()
			require.Eventually(t, func() bool {
				err := f.r.Client.Get(ctx, client.ObjectKeyFromObject(second), second)
				return err == nil && second.Status.Execution != nil && second.Status.Execution.Sandbox != nil
			}, 8*time.Second, 20*time.Millisecond)
			require.NotNil(t, second.Status.Execution)
			require.NotNil(t, second.Status.Execution.Sandbox)
			secondHandle := sandboxkinds.HandleFromStatus(second.Status.Execution.Sandbox)
			require.Eventually(t, func() bool { f.host.mu.Lock(); defer f.host.mu.Unlock(); return len(f.host.workers) == 2 }, 8*time.Second, 20*time.Millisecond, "a persisted logical handle precedes actual supervisor publication")
			// Status takes the broker lock held across Provider.Open/publication, so
			// this read also establishes that the supervisor has been published.
			_, publicationErr := f.host.Runtime.Status(ctx, secondHandle)
			require.NoError(t, publicationErr)
			if disable {
				var installation api.SandboxExecutionAuthority
				require.NoError(t, f.r.Client.Get(ctx, f.r.ExecutionAuthority, &installation))
				installation.Spec.Enabled = false
				require.NoError(t, f.r.Client.Update(ctx, &installation))
				observer := &authorityctrl.Reconciler{Client: f.r.Client, Reader: f.r.Client, Installation: f.r.ExecutionAuthority}
				_, err := observer.Reconcile(ctx, ctrl.Request{NamespacedName: f.r.ExecutionAuthority})
				require.NoError(t, err)
				require.Error(t, f.host.Bootstrap.Check(ctx, f.r.Client), "fresh host observation must detect installation disable")
				require.NoError(t, f.host.Bootstrap.Stop(ctx, f.host.Bridge))
				assert.True(t, f.host.Bootstrap.Disabled())
				f.host.mu.Lock()
				handles := make([]host.Handle, 0, len(f.host.workers))
				for h := range f.host.workers {
					handles = append(handles, h)
				}
				f.host.mu.Unlock()
				require.Len(t, handles, 2)
				for _, h := range handles {
					state, err := f.host.Broker.Status(ctx, h)
					require.NoError(t, err)
					assert.True(t, state.Revoked)
					assert.False(t, state.TerminatedAt.IsZero())
					assert.False(t, state.CleanedAt.IsZero())
				}
				_, err = f.host.Runtime.RecoverInvocation(ctx, sandboxkinds.InvocationIdentity{ToolCallUID: "new-call", OwnerUID: "new-owner", AttemptID: "new-attempt", PolicyDigest: "policy"})
				assert.Error(t, err, "installation disable denies every owner")
			} else {
				hold := fixtureSessionHold(t, f)
				pending, err := authorityctrl.FenceSession(ctx, f.r.Client, f.r.Client, f.owner, []api.SessionHold{*hold})
				require.NoError(t, err)
				assert.True(t, pending)
				state, err := f.host.Runtime.Status(ctx, secondHandle)
				require.NoError(t, err)
				assert.Nil(t, state.Invocation.RevokedAt, "a hold may not revoke unrelated owners")
				require.Eventually(t, func() bool {
					f.host.mu.Lock()
					defer f.host.mu.Unlock()
					for _, w := range f.host.workers {
						select {
						case <-w.stopped:
							return true
						default:
						}
					}
					return false
				}, 5*time.Second, 20*time.Millisecond)
			}
			unblock.Do(func() { close(release) })
			select {
			case err := <-done:
				if err != nil {
					t.Logf("interrupted invocation reconciliation: %v", err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("active invocation did not return")
			}
			if disable {
				select {
				case err := <-queuedDone:
					if err != nil {
						t.Logf("disabled queued invocation reconciliation: %v", err)
					}
				case <-time.After(8 * time.Second):
					t.Fatal("disabled queue did not return")
				}
			}
			if !disable {
				for i := 0; i < 8; i++ {
					f.reconcile(t, first)
					if first.Status.Execution.CleanupCompletedAt != nil {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				select {
				case err := <-queuedDone:
					require.NoError(t, err)
				case <-time.After(8 * time.Second):
					t.Fatal("unrelated queued call did not complete")
				}
				require.NoError(t, f.r.Client.Get(ctx, client.ObjectKeyFromObject(second), second))
				for i := 0; i < 8 && !hasDesktopCondition(second, api.ToolCallConditionSucceeded) && !hasDesktopCondition(second, api.ToolCallConditionFailed); i++ {
					other.reconcile(t, second)
					time.Sleep(20 * time.Millisecond)
				}
				require.True(t, hasDesktopCondition(second, api.ToolCallConditionSucceeded), "unrelated session must still execute: %+v", second.Status)
				assert.Equal(t, DesktopFixtureHTML, fixtureArtifact(t, f.r.Store, second.Status.OutputArtifacts[0].ArtifactRef))
			}
		})
	}
}

func TestDesktopVMHoldReleasedDuringGrantCannotReplayOldAttempt(t *testing.T) {
	f := newDesktopCallFixture(t)
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	var hook, unblock sync.Once
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	f.host.Before = func(at string) {
		if at == "renewal" {
			hook.Do(func() { close(entered); <-release })
		}
	}
	tc := f.createCall(t, "grant-race")
	f.reconcile(t, tc)
	done := make(chan error, 1)
	go func() {
		_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc)})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("signed grant did not reach bridge")
	}
	hold := fixtureSessionHold(t, f)
	fixtureReleaseHold(t, f, hold)
	pending, err := authorityctrl.FenceSession(ctx, f.r.Client, f.r.Client, f.owner, []api.SessionHold{*hold})
	require.NoError(t, err)
	require.True(t, pending)
	unblock.Do(func() { close(release) })
	select {
	case err := <-done:
		if err != nil {
			t.Logf("interrupted invocation reconciliation: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("grant race reconcile did not return")
	}
	for i := 0; i < 8; i++ {
		f.reconcile(t, tc)
		if tc.Status.Execution.CleanupCompletedAt != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NotNil(t, tc.Status.Execution.CleanupCompletedAt)
	assert.Empty(t, tc.Status.StdoutArtifactRef)
	assert.Empty(t, tc.Status.OutputArtifacts)
	old := tc.Status.Execution.Sandbox.Ref
	f.reconcile(t, tc)
	assert.Equal(t, old, tc.Status.Execution.Sandbox.Ref)
	next := f.createCall(t, "after-grant-race")
	for i := 0; i < 8 && !hasDesktopCondition(next, api.ToolCallConditionSucceeded) && !hasDesktopCondition(next, api.ToolCallConditionFailed); i++ {
		f.reconcile(t, next)
		time.Sleep(20 * time.Millisecond)
	}
	require.True(t, hasDesktopCondition(next, api.ToolCallConditionSucceeded), "post-release invocation failed: %+v", next.Status)
	assert.NotEqual(t, old, next.Status.Execution.Sandbox.Ref)
}
