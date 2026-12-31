package agentcmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/wait"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestWaitForRunner(t *testing.T) {
	session := func(status spiceboxv1alpha1.AgentSessionStatus) *spiceboxv1alpha1.AgentSession {
		return &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "s1"}, Status: status}
	}
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "s1-memory-token"}, Data: map[string][]byte{"token": []byte("tok")}}
	cases := []struct {
		name      string
		objs      []client.Object
		wantToken string
		wantErr   []string // substrings; nil means no error
		timeout   bool
	}{
		{name: "runner up and token written: returns the token",
			objs:      []client.Object{session(spiceboxv1alpha1.AgentSessionStatus{RunnerPodName: "s1-runner"}), token},
			wantToken: "tok"},
		{name: "refused by the operator: stops at once with the reason and message",
			objs: []client.Object{session(spiceboxv1alpha1.AgentSessionStatus{
				Phase: spiceboxv1alpha1.AgentSessionPhaseFailed, FailureReason: spiceboxv1alpha1.ReasonAgentSessionNameReused,
				Conditions: []metav1.Condition{{
					Type: spiceboxv1alpha1.AgentSessionConditionFailed, Status: metav1.ConditionTrue,
					Reason: spiceboxv1alpha1.ReasonAgentSessionNameReused, Message: "a deleted session named \"s1\" already had a conversation",
				}},
			})},
			wantErr: []string{"ns1/s1 failed before its runner started", "NameReused", "already had a conversation"}},
		{name: "failed with no condition: stops with the failure reason",
			objs:    []client.Object{session(spiceboxv1alpha1.AgentSessionStatus{Phase: spiceboxv1alpha1.AgentSessionPhaseFailed, FailureReason: "BootFailed"})},
			wantErr: []string{"failed before its runner started: BootFailed"}},
		{name: "runner never named: times out",
			objs:    []client.Object{session(spiceboxv1alpha1.AgentSessionStatus{})},
			wantErr: []string{"waiting for runner pod / memory token"}, timeout: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objs...).Build()

			start := time.Now()
			got, err := waitForRunner(context.Background(), c, "ns1", "s1", 2*time.Second)
			if tc.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, tc.wantToken, got)
				return
			}
			require.Error(t, err)
			for _, want := range tc.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			if tc.timeout {
				assert.ErrorIs(t, err, wait.ErrTimeout)
			} else {
				assert.Less(t, time.Since(start), time.Second, "a failed session must end the wait at once, not at the timeout")
			}
		})
	}
}
