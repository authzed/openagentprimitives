// pkg/controllers/agentsession/admission_handover_test.go
//
// The reconciler's half of an admission handover: when a session is replaced
// (restart, continuation, takeover) while it holds admission, superseding it
// and offering its admission to the replacement are one status write. The
// admitter's half — who gets the room — is admitter/handover_test.go.
package agentsession

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

func TestSupersedeAndHandOver(t *testing.T) {
	now := time.Date(2026, 11, 10, 17, 0, 0, 0, time.UTC)
	earlier := metav1.NewTime(now.Add(-time.Hour))
	admittedCondition := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{
			Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: status, Reason: reason, LastTransitionTime: earlier,
		}
	}

	cases := []struct {
		name    string
		enabled bool
		// stored is the parent as the API server has it.
		stored func(p *spiceboxv1alpha1.AgentSession)
		// stale, when set, changes the copy the reconciler was handed, as a
		// lagging cache would.
		stale func(p *spiceboxv1alpha1.AgentSession)
		// wantReason is the Admitted condition's reason afterwards, "" for
		// no condition at all.
		wantReason     string
		wantHandedOver bool
		wantPhase      string
	}{
		{
			name: "warm Idle parent holding admission: superseded and its admission offered, in one write", enabled: true,
			stored: func(p *spiceboxv1alpha1.AgentSession) {
				p.Status.Conditions = []metav1.Condition{admittedCondition(metav1.ConditionTrue, spiceboxv1alpha1.ReasonAdmitted)}
			},
			wantReason: spiceboxv1alpha1.ReasonAdmissionHandedOver, wantHandedOver: true, wantPhase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
		},
		{
			name: "parent whose pods predate admission, not yet adopted: it holds the room all the same, so it is offered", enabled: true,
			stored:     func(p *spiceboxv1alpha1.AgentSession) { p.Status.RunnerPodName = RunnerPodName(p) },
			wantReason: spiceboxv1alpha1.ReasonAdmissionHandedOver, wantHandedOver: true, wantPhase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
		},
		{
			name: "parent asleep, its admission already released: nothing to offer, its record is left as it was", enabled: true,
			stored: func(p *spiceboxv1alpha1.AgentSession) {
				p.Status.SleptAt = &earlier
				p.Status.Conditions = []metav1.Condition{admittedCondition(metav1.ConditionFalse, spiceboxv1alpha1.ReasonAdmissionReclaimed)}
			},
			wantReason: spiceboxv1alpha1.ReasonAdmissionReclaimed, wantPhase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
		},
		{
			name: "parent already Failed with its pods not yet reaped: a terminal session is not a holder, nothing is offered", enabled: true,
			stored: func(p *spiceboxv1alpha1.AgentSession) {
				p.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseFailed
				p.Status.Conditions = []metav1.Condition{admittedCondition(metav1.ConditionTrue, spiceboxv1alpha1.ReasonAdmitted)}
			},
			wantReason: spiceboxv1alpha1.ReasonAdmitted, wantPhase: spiceboxv1alpha1.AgentSessionPhaseFailed,
		},
		{
			name: "parent that never met admission: no Admitted condition is invented", enabled: true,
			stored:    func(*spiceboxv1alpha1.AgentSession) {},
			wantPhase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
		},
		{
			name: "the reconciler's copy still shows Admitted=True after the release landed: the stored record wins, nothing is offered", enabled: true,
			stored: func(p *spiceboxv1alpha1.AgentSession) {
				p.Status.SleptAt = &earlier
				p.Status.Conditions = []metav1.Condition{admittedCondition(metav1.ConditionFalse, spiceboxv1alpha1.ReasonAdmissionReclaimed)}
			},
			stale: func(p *spiceboxv1alpha1.AgentSession) {
				p.Status.SleptAt = nil
				p.Status.Conditions = []metav1.Condition{admittedCondition(metav1.ConditionTrue, spiceboxv1alpha1.ReasonAdmitted)}
			},
			wantReason: spiceboxv1alpha1.ReasonAdmissionReclaimed, wantPhase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
		},
		{
			name: "admission off: superseded as before, the Admitted condition untouched",
			stored: func(p *spiceboxv1alpha1.AgentSession) {
				p.Status.Conditions = []metav1.Condition{admittedCondition(metav1.ConditionTrue, spiceboxv1alpha1.ReasonAdmitted)}
			},
			wantReason: spiceboxv1alpha1.ReasonAdmitted, wantPhase: spiceboxv1alpha1.AgentSessionPhaseSucceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			parent := &spiceboxv1alpha1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "demo"},
				Spec:       spiceboxv1alpha1.AgentSessionSpec{Class: "demo-agent"},
				Status:     spiceboxv1alpha1.AgentSessionStatus{Phase: spiceboxv1alpha1.AgentSessionPhaseIdle},
			}
			tc.stored(parent)
			statusPatches := 0
			c := fake.NewClientBuilder().
				WithScheme(testfixtures.NewScheme(t)).
				WithObjects(parent.DeepCopy()).
				WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
						statusPatches++
						return cl.SubResource(sub).Patch(ctx, obj, p, opts...)
					},
				}).
				Build()
			r := &Reconciler{Client: c, APIReader: c, AdmissionEnabled: tc.enabled, Now: func() time.Time { return now }}

			var handed spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(parent), &handed), "the reconciler's read")
			if tc.stale != nil {
				tc.stale(&handed)
			}
			require.NoError(t, r.SupersedeAndHandOver(ctx, &handed, "new"))
			assert.Equal(t, 1, statusPatches, "supersession and the offer are one status write, so neither can land without the other")

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(parent), &got), "Get after supersede")
			assert.Equal(t, "new", got.Status.SupersededBy)
			assert.Equal(t, tc.wantPhase, got.Status.Phase)
			assert.True(t, apimeta.IsStatusConditionTrue(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionSupersededByRestart))
			adm := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted)
			if tc.wantReason == "" {
				assert.Nil(t, adm, "no Admitted condition")
				return
			}
			require.NotNil(t, adm, "Admitted condition")
			assert.Equal(t, tc.wantReason, adm.Reason)
			if !tc.wantHandedOver {
				assert.True(t, earlier.Equal(&adm.LastTransitionTime), "an Admitted condition that is not handed over is not touched")
				return
			}
			assert.Equal(t, metav1.ConditionFalse, adm.Status)
			assert.True(t, now.Equal(adm.LastTransitionTime.Time), "the offer is stamped from the reconciler clock: want %v got %v", now, adm.LastTransitionTime)

			// Run again, later, as a retry after a crash would: the offer's
			// time is what bounds it, so it must not move.
			r.Now = func() time.Time { return now.Add(time.Hour) }
			require.NoError(t, r.SupersedeAndHandOver(ctx, &got, "new"))
			var again spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(parent), &again))
			adm = apimeta.FindStatusCondition(again.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted)
			require.NotNil(t, adm)
			assert.Equal(t, spiceboxv1alpha1.ReasonAdmissionHandedOver, adm.Reason)
			assert.True(t, now.Equal(adm.LastTransitionTime.Time), "a repeated supersede does not re-stamp the offer")
		})
	}
}
