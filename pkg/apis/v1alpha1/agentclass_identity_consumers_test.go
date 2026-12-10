package v1alpha1_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// The runner reads the class AgentIdentity, and the per-session Role grants
// that read, only under ResolvesCredentialsInRunner. A sidecar-only class must
// answer false there — its credential is resolved controller-side — while still
// counting as a consumer for the AgentIdentityInUse warning.
//
// ConsumesAgentIdentity is the narrower, diagnostic-only question: does any
// tool actually draw on the class identity? userPassthrough and bundles that
// name their own identity answer no, while ResolvesCredentialsInRunner stays
// the coarser superset that the Role grant and the runner read share.
func TestAgentClassSpec_IdentityConsumers(t *testing.T) {
	mcp := []v1.AgentClassMCPServerRef{{Name: "gh", Ref: "gh"}}
	bundles := []v1.ToolBundle{{Name: "sh", Class: "sh"}}
	ownIdentityBundles := []v1.ToolBundle{{Name: "sh", Class: "sh", AgentIdentity: "bundle-id"}}
	mixedBundles := []v1.ToolBundle{{Name: "sh", Class: "sh", AgentIdentity: "bundle-id"}, {Name: "py", Class: "py"}}
	sidecars := []v1.AgentClassSidecarToolboxRef{{Name: "box", Ref: "box"}}
	passthrough := v1.IdentityModeUserPassthrough

	cases := []struct {
		name         string
		spec         *v1.AgentClassSpec
		wantInRunner bool
		wantConsumes bool
	}{
		{name: "nil spec: neither", spec: nil},
		{name: "no tools: neither", spec: &v1.AgentClassSpec{}},
		{name: "MCPServers: runner-side and consumes", spec: &v1.AgentClassSpec{MCPServers: mcp}, wantInRunner: true, wantConsumes: true},
		{name: "ToolBundles: runner-side and consumes", spec: &v1.AgentClassSpec{ToolBundles: bundles}, wantInRunner: true, wantConsumes: true},
		{name: "SidecarToolboxes only: consumes but NOT runner-side", spec: &v1.AgentClassSpec{SidecarToolboxes: sidecars}, wantConsumes: true},
		{name: "sidecar plus MCP: runner-side and consumes", spec: &v1.AgentClassSpec{SidecarToolboxes: sidecars, MCPServers: mcp}, wantInRunner: true, wantConsumes: true},
		{name: "every ToolBundle names its own identity: runner-side but does NOT consume", spec: &v1.AgentClassSpec{ToolBundles: ownIdentityBundles}, wantInRunner: true},
		{name: "one ToolBundle without its own identity: consumes", spec: &v1.AgentClassSpec{ToolBundles: mixedBundles}, wantInRunner: true, wantConsumes: true},
		{name: "own-identity ToolBundles plus MCP: consumes", spec: &v1.AgentClassSpec{ToolBundles: ownIdentityBundles, MCPServers: mcp}, wantInRunner: true, wantConsumes: true},
		{name: "userPassthrough with MCP and ToolBundles: runner-side but does NOT consume", spec: &v1.AgentClassSpec{IdentityMode: passthrough, MCPServers: mcp, ToolBundles: bundles}, wantInRunner: true},
		{name: "userPassthrough with a SidecarToolbox: consumes", spec: &v1.AgentClassSpec{IdentityMode: passthrough, SidecarToolboxes: sidecars}, wantConsumes: true},
		{name: "ask mode with MCP: consumes (may resolve to agent)", spec: &v1.AgentClassSpec{IdentityMode: v1.IdentityModeAsk, MCPServers: mcp}, wantInRunner: true, wantConsumes: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantInRunner, tc.spec.ResolvesCredentialsInRunner(), "ResolvesCredentialsInRunner")
			assert.Equal(t, tc.wantConsumes, tc.spec.ConsumesAgentIdentity(), "ConsumesAgentIdentity")
		})
	}
}
