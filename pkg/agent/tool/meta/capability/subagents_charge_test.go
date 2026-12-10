package capability

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func TestSubagentsOffer_PassesTheChargeHookToDelegate(t *testing.T) {
	var charged []string
	c, ok := Lookup("subagents")
	require.True(t, ok)
	tools, skip := c.Offer(OfferContext{
		Ctx:     context.Background(),
		Class:   &spiceboxv1alpha1.AgentClass{Spec: spiceboxv1alpha1.AgentClassSpec{Subagents: []string{"demo-coder"}}},
		Session: &spiceboxv1alpha1.AgentSession{},
		Env: RunnerEnv{
			SubagentCreate: func(_ context.Context, sr *spiceboxv1alpha1.SubagentRequest) error { sr.Name = "req-1"; return nil },
			SubagentPoll: func(context.Context, string) (*spiceboxv1alpha1.SubagentRequest, error) {
				return &spiceboxv1alpha1.SubagentRequest{Status: spiceboxv1alpha1.SubagentRequestStatus{
					Phase: spiceboxv1alpha1.SubagentRequestPhaseSucceeded, Result: "ok",
					ChildUsage: &spiceboxv1alpha1.AgentSessionProgress{TurnCount: 2},
				}}, nil
			},
			ChargeDelegatedUsage: func(request string, _ spiceboxv1alpha1.AgentSessionProgress) {
				charged = append(charged, request)
			},
		},
	})
	require.Nil(t, skip)
	for _, tl := range tools {
		if tl.Name() != "delegate" {
			continue
		}
		_, err := tl.Execute(context.Background(), json.RawMessage(`{"agent":"demo-coder","task":"t"}`), nil)
		require.NoError(t, err)
	}
	assert.Len(t, charged, 1, "the runner's charge hook reaches the delegate tool")
}
