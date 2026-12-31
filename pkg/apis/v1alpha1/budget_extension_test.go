package v1alpha1_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func granted(ref string, amount time.Duration) spiceboxv1alpha1.BudgetExtensionDecision {
	return spiceboxv1alpha1.BudgetExtensionDecision{
		RequestRef: ref,
		Outcome:    spiceboxv1alpha1.BudgetExtensionGranted,
		Amount:     metav1.Duration{Duration: amount},
	}
}

func sessionWithDecisions(ds ...spiceboxv1alpha1.BudgetExtensionDecision) *spiceboxv1alpha1.AgentSession {
	return &spiceboxv1alpha1.AgentSession{
		Status: spiceboxv1alpha1.AgentSessionStatus{BudgetExtensions: ds},
	}
}

func TestGrantedBudgetExtension(t *testing.T) {
	declined := spiceboxv1alpha1.BudgetExtensionDecision{
		RequestRef: "r3",
		Outcome:    spiceboxv1alpha1.BudgetExtensionDeclined,
		// An amount on a decline must never count.
		Amount: metav1.Duration{Duration: 5 * time.Hour},
	}
	cases := []struct {
		name string
		sess *spiceboxv1alpha1.AgentSession
		want time.Duration
	}{
		{name: "nil session: zero", sess: nil, want: 0},
		{name: "no decisions: zero", sess: sessionWithDecisions(), want: 0},
		{
			name: "two granted and one declined: only the grants are summed",
			sess: sessionWithDecisions(granted("r1", 2*time.Hour), granted("r2", time.Hour), declined),
			want: 3 * time.Hour,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, spiceboxv1alpha1.GrantedBudgetExtension(tc.sess))
		})
	}
}

func TestBudgetExtensionRequestRef(t *testing.T) {
	refFor := func(uid types.UID, asks int32) string {
		return spiceboxv1alpha1.BudgetExtensionRequestRef(&spiceboxv1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "demo-agent-1", UID: uid},
			Status:     spiceboxv1alpha1.AgentSessionStatus{BudgetExtensionAsks: asks},
		})
	}
	assert.Equal(t, "budget-extension-default-demo-agent-1-uid-a-2", refFor("uid-a", 2))
	assert.Equal(t, refFor("uid-a", 2), refFor("uid-a", 2), "the same ask always has the same ref")
	assert.NotEqual(t, refFor("uid-a", 1), refFor("uid-a", 2), "each ask has its own ref")
	assert.NotEqual(t, refFor("uid-a", 1), refFor("uid-b", 1),
		"a session re-created under the same name does not reuse its predecessor's ref")
	assert.Equal(t, refFor("", 1), refFor("", 1), "a session with no UID still has a stable ref")
}

func TestFormatBudgetDuration(t *testing.T) {
	cases := []struct {
		name string
		d    time.Duration
		want string
	}{
		{name: "whole hours: hours only", d: 2 * time.Hour, want: "2h"},
		{name: "a day: still hours", d: 24 * time.Hour, want: "24h"},
		{name: "hours ending in zero: zero kept", d: 20 * time.Hour, want: "20h"},
		{name: "hours and minutes: both", d: 90 * time.Minute, want: "1h30m"},
		{name: "hours and ten minutes: zero kept", d: 2*time.Hour + 10*time.Minute, want: "2h10m"},
		{name: "minutes only", d: 45 * time.Minute, want: "45m"},
		{name: "minutes ending in zero: zero kept", d: 10 * time.Minute, want: "10m"},
		{name: "seconds: rounded to the minute", d: 2*time.Hour + time.Minute + 10*time.Second, want: "2h1m"},
		{name: "rounds up to the hour: hours only", d: 59*time.Minute + 40*time.Second, want: "1h"},
		{name: "one minute", d: time.Minute, want: "1m"},
		{name: "just under a minute: in words", d: 59 * time.Second, want: "less than a minute"},
		{name: "a second: in words", d: time.Second, want: "less than a minute"},
		{name: "zero: 0s", d: 0, want: "0s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, spiceboxv1alpha1.FormatBudgetDuration(tc.d))
		})
	}
}

func TestBudgetExtensionDecisionFor(t *testing.T) {
	sess := sessionWithDecisions(granted("r1", time.Hour), granted("r2", 2*time.Hour))
	cases := []struct {
		name string
		sess *spiceboxv1alpha1.AgentSession
		ref  string
		want *spiceboxv1alpha1.BudgetExtensionDecision
	}{
		{name: "matching ref: that entry", sess: sess, ref: "r2", want: &sess.Status.BudgetExtensions[1]},
		{name: "unknown ref: nil", sess: sess, ref: "r9", want: nil},
		{name: "nil session: nil", sess: nil, ref: "r1", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := spiceboxv1alpha1.BudgetExtensionDecisionFor(tc.sess, tc.ref)
			if tc.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, *tc.want, *got)
		})
	}
}

// The park is left by a decision on the extension request, not by an incoming
// message, so a wake stamp must not respawn the runner.
func TestWakeEligible_AwaitingBudgetExtensionIsNot(t *testing.T) {
	sess := &spiceboxv1alpha1.AgentSession{
		Status: spiceboxv1alpha1.AgentSessionStatus{Phase: spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension},
	}
	assert.False(t, spiceboxv1alpha1.WakeEligible(sess))
}
