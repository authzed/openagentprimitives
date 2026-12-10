package meta

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestDelegateTool_ChargesTheChildsUsage(t *testing.T) {
	usage := &v1.AgentSessionProgress{TurnCount: 4, InputTokens: 3000, OutputTokens: 500}
	cases := []struct {
		name       string
		status     v1.SubagentRequestStatus
		wantCharge bool
	}{
		{"succeeded with usage: charged", v1.SubagentRequestStatus{Phase: v1.SubagentRequestPhaseSucceeded, Result: "ok", ChildUsage: usage}, true},
		{"failed with usage: charged, the work was still spent", v1.SubagentRequestStatus{Phase: v1.SubagentRequestPhaseFailed, ChildUsage: usage}, true},
		{"succeeded with no usage recorded: nothing to charge", v1.SubagentRequestStatus{Phase: v1.SubagentRequestPhaseSucceeded, Result: "ok"}, false},
		{"denied: no child ran, nothing to charge", v1.SubagentRequestStatus{Phase: v1.SubagentRequestPhaseDenied}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var charged []v1.AgentSessionProgress
			var chargedFor []string
			tl := NewDelegateTool(DelegateConfig{
				Namespace: "ns", SessionName: "demo-parent",
				Create: func(_ context.Context, sr *v1.SubagentRequest) error { sr.Name = "req-1"; return nil },
				Poll: func(_ context.Context, _ string) (*v1.SubagentRequest, error) {
					return &v1.SubagentRequest{Status: tc.status}, nil
				},
				ChargeUsage: func(request string, u v1.AgentSessionProgress) {
					chargedFor = append(chargedFor, request)
					charged = append(charged, u)
				},
				PollInterval: time.Millisecond,
			})

			_, err := tl.Execute(context.Background(), json.RawMessage(`{"agent":"demo-coder","task":"do the thing"}`), nil)
			require.NoError(t, err)
			if !tc.wantCharge {
				assert.Empty(t, charged)
				return
			}
			require.Len(t, charged, 1)
			assert.Equal(t, *usage, charged[0])
			assert.NotEmpty(t, chargedFor[0], "the charge names the request, so a repeat read can be ignored")
		})
	}
}
