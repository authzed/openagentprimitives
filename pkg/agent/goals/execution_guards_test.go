package goals_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authzed/openagentprimitives/pkg/agent/goals"
	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// guardedClass is a class that meets every execution guard: enforcing
// information-leakage, tool-call and plan gates, fresh plans, no auto-approve,
// no widened session access.
func guardedClass() *v1.AgentClass {
	requirePlan := true
	return &v1.AgentClass{Spec: v1.AgentClassSpec{Authz: &v1.AuthzBlock{
		InformationLeakage: &v1.InformationLeakagePolicy{Mode: "enforcing"},
		ToolCalls:          &v1.ToolCallsAuthz{Mode: "enforcing"},
		PlanGate: &v1.PlanGateConfig{
			Mode:        "enforcing",
			RequirePlan: &requirePlan,
			Rendering:   &v1.PlanRendering{MaxAutoApproveHandles: 0},
		},
	}}}
}

func TestCheckExecutionGuards(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*v1.AgentClass)
		ok     bool
	}{
		{"fully enforcing class: passes", func(*v1.AgentClass) {}, true},
		{"plan gate logging: refused", func(c *v1.AgentClass) { c.Spec.Authz.PlanGate.Mode = "logging" }, false},
		{"plans not required: refused", func(c *v1.AgentClass) { f := false; c.Spec.Authz.PlanGate.RequirePlan = &f }, false},
		{"auto-approve allowed: refused", func(c *v1.AgentClass) { c.Spec.Authz.PlanGate.Rendering.MaxAutoApproveHandles = 1 }, false},
		{"tool calls permissive: refused", func(c *v1.AgentClass) { c.Spec.Authz.ToolCalls.Mode = "permissive" }, false},
		{"widened session access: refused", func(c *v1.AgentClass) {
			c.Spec.Authz.Session = &v1.SessionAuthz{InteractPermission: "agentclass:ns/x#starter"}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := guardedClass()
			tc.mutate(c)
			err := goals.CheckExecutionGuards(c)
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, goals.ErrDenied)
		})
	}
}

func TestCheckSkillsCommitPinned(t *testing.T) {
	commit := strings.Repeat("ab", 20)
	cases := []struct {
		name string
		ref  string
		ok   bool
	}{
		{"pinned to a commit: passes", "github.com/o/r//skills/s@" + commit, true},
		{"pinned to a branch: refused", "github.com/o/r//skills/s@main", false},
		{"not pinned: refused", "github.com/o/r//skills/s", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &v1.AgentClass{Spec: v1.AgentClassSpec{Skills: []v1.AgentSkill{{Ref: tc.ref}}}}
			err := goals.CheckSkillsCommitPinned(c)
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, goals.ErrDenied)
		})
	}
	assert.NoError(t, goals.CheckSkillsCommitPinned(&v1.AgentClass{}), "a class with no skills has nothing to pin")
}

func TestCheckRunsOwnedByManagers(t *testing.T) {
	cases := []struct {
		name     string
		ceiling  *v1.OwnerCeiling
		wantMode string // "" when the managers own the runs
	}{
		{name: "no ceiling: the managers own the runs"},
		{name: "empty ceiling: the managers own the runs", ceiling: &v1.OwnerCeiling{}},
		{name: "fixed ceiling: refused, it would own the runs instead", ceiling: &v1.OwnerCeiling{Fixed: "group:admins#member"}, wantMode: "fixed"},
		{name: "starterOnly ceiling: refused, a run has no starter", ceiling: &v1.OwnerCeiling{StarterOnly: true}, wantMode: "starterOnly"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			class := guardedClass()
			class.Spec.Authz.OwnerCeiling = tc.ceiling
			err := goals.CheckRunsOwnedByManagers(class)
			if tc.wantMode == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, goals.ErrDenied)
			assert.ErrorContains(t, err, "("+tc.wantMode+") would override")
		})
	}
}
