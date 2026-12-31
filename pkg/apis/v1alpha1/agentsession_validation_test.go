//go:build integration

// pkg/apis/v1alpha1/agentsession_validation_test.go
//
// Integration test for the AgentSessionSpec CEL validation gating
// spec.parent immutability:
//   - unset -> set is legal (a delegated child names its parent once).
//   - set -> the same value is legal (a re-apply must not be rejected).
//   - set -> a different value is REJECTED (repointing would silently move a
//     running session's approval and transcript-read standing to a
//     different set of humans).
//   - set -> unset is REJECTED (removing parent must not silently detach
//     standing either).
//
// Runs against a real envtest apiserver (via pkg/controllers/testenv) so the
// assertion exercises the generated CRD's XValidation rule directly, not a
// Go-level pre-check that could drift from what's actually installed. This
// is the repo's first XValidation marker to use oldSelf (transition
// semantics) and whole-object `==`, so nothing else proves this CEL shape
// survives the apiserver's type-checker — see the sibling pattern in
// agentclass_validation_test.go, which this mirrors.
package v1alpha1_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// newParentTestSession builds a minimally-valid AgentSession (class + prompt
// are the only spec-required fields) with the given name, for exercising the
// spec.parent immutability CEL rule in isolation.
func newParentTestSession(name string) *v1alpha1.AgentSession {
	return &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.AgentSessionSpec{
			Class:  "demo-agent",
			Prompt: v1alpha1.PromptSource{Inline: "hello"},
		},
	}
}

func TestAgentSessionParentImmutableCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	parentA := v1alpha1.NamespacedRef{Namespace: "default", Name: "session-a"}
	parentB := v1alpha1.NamespacedRef{Namespace: "default", Name: "session-b"}

	t.Run("unset to set: allowed (first set is legal)", func(t *testing.T) {
		sess := newParentTestSession("parent-unset-to-set")
		require.NoError(t, env.Client.Create(ctx, sess), "creating with no parent")

		sess.Spec.Parent = parentA.DeepCopy()
		assert.NoError(t, env.Client.Update(ctx, sess), "setting parent for the first time must be allowed")
	})

	t.Run("A to A: allowed (a re-apply must not be rejected)", func(t *testing.T) {
		sess := newParentTestSession("parent-noop-update")
		sess.Spec.Parent = parentA.DeepCopy()
		require.NoError(t, env.Client.Create(ctx, sess), "creating with parent already set")

		var fresh v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before re-apply")
		fresh.Spec.Parent = parentA.DeepCopy()
		assert.NoError(t, env.Client.Update(ctx, &fresh), "re-applying the same parent value must be a no-op, not a rejection")
	})

	// This is the load-bearing case: a rule that only refuses REMOVING parent
	// would still pass every other case here and fail only here.
	t.Run("A to B: rejected (repointing to a different session)", func(t *testing.T) {
		sess := newParentTestSession("parent-repoint-rejected")
		sess.Spec.Parent = parentA.DeepCopy()
		require.NoError(t, env.Client.Create(ctx, sess), "creating with parent already set")

		var fresh v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before repoint attempt")
		fresh.Spec.Parent = parentB.DeepCopy()
		err := env.Client.Update(ctx, &fresh)
		require.Error(t, err, "repointing parent to a different session must be rejected")
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.parent is immutable once set")
	})

	t.Run("A to unset: rejected (clearing parent once set)", func(t *testing.T) {
		sess := newParentTestSession("parent-remove-rejected")
		sess.Spec.Parent = parentA.DeepCopy()
		require.NoError(t, env.Client.Create(ctx, sess), "creating with parent already set")

		var fresh v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before removal attempt")
		fresh.Spec.Parent = nil
		err := env.Client.Update(ctx, &fresh)
		require.Error(t, err, "removing parent once set must be rejected")
		assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
		assert.Contains(t, err.Error(), "spec.parent is immutable once set")
	})
}

// TestAgentSessionForkedFromImmutableCEL pins spec.forkedFrom as fully
// immutable after create: unlike parent, it may not even be ADDED later. The
// field is creator-chosen and unverified, so a value that could change after
// the operator first reconciled the session would be a lever with no owner.
func TestAgentSessionForkedFromImmutableCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	const msg = "spec.forkedFrom is immutable"
	cases := []struct {
		name       string
		createWith string
		updateTo   string
		wantErr    bool
	}{
		{name: "A to A: allowed (a re-apply is a no-op)", createWith: "session-a", updateTo: "session-a", wantErr: false},
		{name: "unset to unset: allowed (unrelated spec edits are untouched)", createWith: "", updateTo: "", wantErr: false},
		{name: "unset to A: rejected (adding after create)", createWith: "", updateTo: "session-a", wantErr: true},
		{name: "A to unset: rejected (removing)", createWith: "session-a", updateTo: "", wantErr: true},
		{name: "A to B: rejected (repointing)", createWith: "session-a", updateTo: "session-b", wantErr: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newParentTestSession(fmt.Sprintf("forkedfrom-%d", i))
			sess.Spec.ForkedFrom = tc.createWith
			require.NoError(t, env.Client.Create(ctx, sess), "create")

			var fresh v1alpha1.AgentSession
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before update")
			fresh.Spec.ForkedFrom = tc.updateTo
			fresh.Spec.Prompt.Inline = "edited"
			err := env.Client.Update(ctx, &fresh)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
			assert.Contains(t, err.Error(), msg)
		})
	}
}

func TestAgentSessionAgentIdentityImmutableCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	const msg = "spec.agentIdentity is immutable"
	cases := []struct {
		name       string
		createWith string
		updateTo   string
		wantErr    bool
	}{
		{name: "A to A: allowed (a re-apply is a no-op)", createWith: "identity-a", updateTo: "identity-a", wantErr: false},
		{name: "unset to unset: allowed (unrelated spec edits are untouched)", createWith: "", updateTo: "", wantErr: false},
		{name: "unset to A: rejected (adding after create)", createWith: "", updateTo: "identity-a", wantErr: true},
		{name: "A to unset: rejected (removing)", createWith: "identity-a", updateTo: "", wantErr: true},
		{name: "A to B: rejected (repointing)", createWith: "identity-a", updateTo: "identity-b", wantErr: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newParentTestSession(fmt.Sprintf("agentidentity-%d", i))
			sess.Spec.AgentIdentity = tc.createWith
			require.NoError(t, env.Client.Create(ctx, sess), "create")

			var fresh v1alpha1.AgentSession
			require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &fresh), "Get before update")
			fresh.Spec.AgentIdentity = tc.updateTo
			fresh.Spec.Prompt.Inline = "edited"
			err := env.Client.Update(ctx, &fresh)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid API error, got: %v", err)
			assert.Contains(t, err.Error(), msg)
		})
	}
}

// agentSessionCRDName is the AgentSession CustomResourceDefinition's own name.
const agentSessionCRDName = "agentsessions.agentprimitives.authzed.com"

// eventually polls fn until it reports true, and fails the test if it has not
// by the time d has passed.
func eventually(t *testing.T, d time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("condition never became true within %v", d)
}

// createBeforeNameRules creates sessions the way an install older than the
// name rules admitted them: it takes the rules out of the installed CRD,
// creates the sessions, and puts the rules back. Each session is created with
// a finalizer, as the controller stamps one on every session it reconciles.
//
// It returns only once the API server is enforcing the rules again, so
// everything the caller does next is judged by the CRD as it ships. The CRD is
// shared by every test in the package, so the rules are also put back when this
// fails partway: a failure here must not leave later tests running against a
// CRD that admits any name.
func createBeforeNameRules(t *testing.T, env *testenv.Env, names ...string) {
	t.Helper()
	ctx := context.Background()

	sch := apiruntime.NewScheme()
	require.NoError(t, apiextensionsv1.AddToScheme(sch))
	crds, err := client.New(env.Cfg, client.Options{Scheme: sch})
	require.NoError(t, err, "client for the CRD itself")

	// setRootRules swaps the object-level rules (the two name rules are the
	// only ones there) and returns what they were. The API server writes the
	// CRD's status on its own schedule, so the update retries on conflict.
	setRootRules := func(rules apiextensionsv1.ValidationRules) apiextensionsv1.ValidationRules {
		var was apiextensionsv1.ValidationRules
		require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var crd apiextensionsv1.CustomResourceDefinition
			if err := crds.Get(ctx, client.ObjectKey{Name: agentSessionCRDName}, &crd); err != nil {
				return err
			}
			root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
			was = root.XValidations
			root.XValidations = rules
			return crds.Update(ctx, &crd)
		}), "rewriting the AgentSession CRD's object-level rules")
		return was
	}
	// The API server swaps a changed schema in a moment after the CRD write,
	// so each change is waited for with a dry-run create of a name over the
	// limit, which stores nothing.
	overLimitAdmitted := func() bool {
		probe := newParentTestSession("name-rule-probe-" + strings.Repeat("a", 54))
		return env.Client.Create(ctx, probe, client.DryRunAll) == nil
	}

	shipped := setRootRules(nil)
	restored := false
	restore := func() {
		if restored {
			return
		}
		// Marked only once the write has landed: setRootRules stops the test on
		// a failed write, and the cleanup must then try again, not skip.
		setRootRules(shipped)
		restored = true
		eventually(t, 30*time.Second, func() bool { return !overLimitAdmitted() })
	}
	t.Cleanup(restore)
	require.Len(t, shipped, 2, "the name rules are expected to be the only object-level rules on AgentSession")
	eventually(t, 30*time.Second, overLimitAdmitted)

	for _, name := range names {
		sess := newParentTestSession(name)
		sess.Finalizers = []string{v1alpha1.FinalizerAgentSession}
		require.NoError(t, env.Client.Create(ctx, sess), "creating %q while the name rules are absent", name)
	}

	restore()
}

// A session's name is stamped as a label value on its pods, claims and network
// policies, and is one token of its message subjects and authorization object
// id. A name the API server would otherwise accept (253 bytes, dots) used to be
// admitted and then never run. The CRD refuses it at creation instead, with a
// message that states the rule, and admits everything up to the limit.
//
// The rules judge a name only when the session is created. A session admitted
// before they existed keeps its name for life, and every later write to it (a
// status update, a label, the finalizer coming off) has to go on being
// accepted, or it could never finish or be deleted.
func TestAgentSessionNameCEL(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()

	cases := []struct {
		name        string
		sessionName string
		wantErr     string
	}{
		{name: "short name: admitted", sessionName: "name-rule-short"},
		{name: "53 bytes: admitted", sessionName: "name-rule-" + strings.Repeat("a", 43)},
		{name: "54 bytes, the limit: admitted", sessionName: "name-rule-" + strings.Repeat("a", 44)},
		{
			// The reviewer's collision needed a session this long: its
			// workspace Job name could only fit by being shortened.
			name:        "55 bytes, one over: refused, naming the limit",
			sessionName: "name-rule-" + strings.Repeat("a", 45),
			wantErr:     "metadata.name must be at most 54 characters",
		},
		{
			name:        "63 bytes, the old limit: refused, naming the limit",
			sessionName: "name-rule-" + strings.Repeat("a", 53),
			wantErr:     "metadata.name must be at most 54 characters",
		},
		{
			name:        "253 bytes, the longest the API server allows: refused, naming the limit",
			sessionName: "name-rule-" + strings.Repeat("a", 243),
			wantErr:     "metadata.name must be at most 54 characters",
		},
		{
			name:        "short dotted name: refused, naming the dot",
			sessionName: "name-rule.dotted",
			wantErr:     "metadata.name must not contain a dot",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := env.Client.Create(ctx, newParentTestSession(tc.sessionName))

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "a name its own pods cannot carry must be refused at creation")
			assert.True(t, apierrors.IsInvalid(err), "want an Invalid admission error, got %v", err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	// The platform's own composers must never be the ones refused: the longest
	// names they produce are admitted.
	t.Run("longest delegated child name: admitted", func(t *testing.T) {
		parent := "name-rule-" + strings.Repeat("p", 53)
		child := v1alpha1.SubagentRequestGenerateName(parent) + "x7k2p" + v1alpha1.DelegatedChildNameSuffix
		sess := newParentTestSession(child)
		sess.Spec.Parent = &v1alpha1.NamespacedRef{Namespace: "default", Name: parent}

		require.NoError(t, env.Client.Create(ctx, sess))

		var got v1alpha1.AgentSession
		require.NoError(t, env.Client.Get(ctx, client.ObjectKeyFromObject(sess), &got))
		require.NotNil(t, got.Spec.Parent)
		assert.Equal(t, parent, got.Spec.Parent.Name,
			"the child's name no longer spells its parent out, so spec.parent is what ties them")
	})

	t.Run("longest directly-started session name, with its Channel's label: admitted", func(t *testing.T) {
		sess := newParentTestSession(v1alpha1.NewClassSessionName(strings.Repeat("team.agent", 25) + "abc")) // a 253-byte class
		sess.Labels = map[string]string{v1alpha1.LabelChannelName: sess.Name + v1alpha1.SessionChannelNameSuffix}

		require.NoError(t, env.Client.Create(ctx, sess))
	})

	// Declared last: it rewrites the installed CRD and restores it, and the
	// cases above should all have run against the CRD untouched.
	t.Run("a session that predates the rules", func(t *testing.T) {
		longName := "name-rule-predates-" + strings.Repeat("l", 54) // 73 bytes
		// Admitted under the old 63-byte limit, past the 54 that holds now.
		oldLimitName := "name-rule-predates-" + strings.Repeat("m", 41) // 60 bytes
		const dottedName = "name-rule-predates.dotted"
		createBeforeNameRules(t, env, longName, oldLimitName, dottedName)

		for _, name := range []string{longName, oldLimitName, dottedName} {
			key := client.ObjectKey{Namespace: "default", Name: name}
			get := func(t *testing.T) *v1alpha1.AgentSession {
				t.Helper()
				var sess v1alpha1.AgentSession
				require.NoError(t, env.Client.Get(ctx, key, &sess))
				return &sess
			}

			t.Run(name+": status update accepted", func(t *testing.T) {
				sess := get(t)
				sess.Status.Phase = v1alpha1.AgentSessionPhaseRunning
				require.NoError(t, env.Client.Status().Update(ctx, sess))
				assert.Equal(t, v1alpha1.AgentSessionPhaseRunning, get(t).Status.Phase)
			})

			t.Run(name+": label update accepted", func(t *testing.T) {
				sess := get(t)
				sess.Labels = map[string]string{"name-rule-test": "relabelled"}
				require.NoError(t, env.Client.Update(ctx, sess))
				assert.Equal(t, "relabelled", get(t).Labels["name-rule-test"])
			})

			// The order a real deletion takes: the delete only marks the
			// session, and it is the finalizer's removal, an update like any
			// other, that lets it go.
			t.Run(name+": deleted once its finalizer is removed", func(t *testing.T) {
				require.NoError(t, env.Client.Delete(ctx, get(t)))
				sess := get(t)
				require.False(t, sess.DeletionTimestamp.IsZero(), "the finalizer holds the session while it terminates")

				sess.Finalizers = nil
				require.NoError(t, env.Client.Update(ctx, sess), "removing the finalizer must not be refused over the name")

				eventually(t, 10*time.Second, func() bool {
					return apierrors.IsNotFound(env.Client.Get(ctx, key, &v1alpha1.AgentSession{}))
				})
			})
		}

		// Letting old names through must not have let new ones in.
		refused := []struct {
			name        string
			sessionName string
			wantErr     string
		}{
			{
				name:        "a new 55-byte name: still refused",
				sessionName: "name-rule-" + strings.Repeat("b", 45),
				wantErr:     "metadata.name must be at most 54 characters",
			},
			{
				name:        "a new dotted name: still refused",
				sessionName: "name-rule.dotted-again",
				wantErr:     "metadata.name must not contain a dot",
			},
			{
				name:        "the deleted long name, created again: refused",
				sessionName: longName,
				wantErr:     "metadata.name must be at most 54 characters",
			},
			{
				name:        "the deleted 60-byte name, created again: refused",
				sessionName: oldLimitName,
				wantErr:     "metadata.name must be at most 54 characters",
			},
		}
		for _, tc := range refused {
			t.Run(tc.name, func(t *testing.T) {
				err := env.Client.Create(ctx, newParentTestSession(tc.sessionName))
				require.Error(t, err)
				assert.True(t, apierrors.IsInvalid(err), "want an Invalid admission error, got %v", err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})
}
