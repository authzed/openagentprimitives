package runner

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/pipeline"
	mcpprobe "github.com/authzed/openagentprimitives/pkg/tools/mcp/probe"
	mcptest "github.com/authzed/openagentprimitives/pkg/tools/mcp/testing"
)

// dashServer is a real MCP server with the three kinds of tool a dashboard
// sidecar has. reply is what "refresh" answers.
func dashServer(t *testing.T, reply string) *httptest.Server {
	t.Helper()
	page := &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
		URI: "ui://dash/main", MIMEType: "text/html", Text: "<p>dashboard</p>",
	}}}}
	srv := mcptest.NewCallServer(mcptest.CallServerOpts{Tools: map[string]mcptest.ToolHandler{
		"show":    mcptest.StaticTool(page),
		"refresh": mcptest.StaticTool(mcptest.TextResult(reply, false)),
		"publish": mcptest.StaticTool(mcptest.TextResult("published", false)),
	}})
	t.Cleanup(srv.Close)
	return srv
}

// dashToolbox is the toolbox "dash-box", referenced under the prefix "dash".
func dashToolbox(t *testing.T, srv *httptest.Server, ui *spiceboxv1alpha1.MCPUIAppToolsSpec) spiceboxv1alpha1.ResolvedSidecarToolbox {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	port, err := strconv.ParseInt(u.Port(), 10, 32)
	require.NoError(t, err)
	readonly := &authz.Permission{StateImpact: authz.Readonly}
	app := func(name string) spiceboxv1alpha1.MCPServerTool {
		tl := spiceboxv1alpha1.MCPServerTool{Name: name, Permission: readonly, Visibility: []string{"app"}}
		tl.Effects.ReadOnly = true
		return tl
	}
	show := app("show")
	show.Visibility = nil // the model's
	return spiceboxv1alpha1.ResolvedSidecarToolbox{
		Name: "dash", Ref: "dash-box", Port: int32(port),
		Spec: spiceboxv1alpha1.SidecarToolboxSpec{
			Name: "dash-box", MCPUIAppTools: ui,
			Tools: []spiceboxv1alpha1.MCPServerTool{show, app("refresh")},
		},
	}
}

// bootSidecar takes rt through the runner's own steps: probe, synthesize, and
// the browser-tool grant. other adds an app tool from elsewhere in the session.
func bootSidecar(t *testing.T, rt spiceboxv1alpha1.ResolvedSidecarToolbox, other ...tool.Tool) (l *Loop, llm []tool.Tool) {
	t.Helper()
	prober := func(ctx context.Context, u string) ([]mcpprobe.Tool, error) {
		return (&mcpprobe.Client{HTTP: http.DefaultClient, URL: u}).ListTools(ctx, "", "")
	}
	built, err := ProbeSynthSidecar(context.Background(), "http://127.0.0.1:"+strconv.Itoa(int(rt.Port)), rt, prober, nil, nil, nil, nil)
	require.NoError(t, err)

	var apps AppToolSources
	apps.AddSidecar(rt, built.AppTools)
	if len(other) > 0 {
		apps.Tools = append(apps.Tools, other...)
		apps.Origins = append(apps.Origins, AppToolOrigin("dash-box", true, other))
	}
	// The grant names every tool, the model's included, so a refusal below is
	// the toolbox's doing and not the grant's.
	names := []string{"dash_show", "dash_refresh", "billing_charge"}
	reg := map[string]tool.Tool{}
	for _, tl := range MaterializeAppTools(slog.Default(), AppToolsLogContext{}, names, apps.Origins,
		&spiceboxv1alpha1.AgentClassUIGrant{GrantedTools: names}, apps.Tools) {
		reg[tl.Name()] = tl
	}
	l = newAppLoop(t, pipeline.NewRegistry(), reg)
	l.AppToolRateLimiter = NewAppToolRateLimiter(apps.CallsPerMin, time.Now)
	return l, built.LLMTools
}

func TestSidecarAppTools_CallsFromAWidget(t *testing.T) {
	const box = "sidecartoolbox/dash-box"
	on := &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true}
	billing := &fakeAppTool{
		name: "billing_charge", origin: "mcpserver/billing", roHint: true,
		perm: authz.Permission{StateImpact: authz.Readonly}, result: tool.Result{Content: "charged"},
	}
	cases := []struct {
		name   string
		ui     *spiceboxv1alpha1.MCPUIAppToolsSpec
		tool   string
		origin string // of the calling widget
		want   string
	}{
		{name: "not enabled: the app tool cannot be called", tool: "dash_refresh", origin: box, want: channelevents.AppToolCallStatusNotFound},
		{name: "enabled false: the app tool cannot be called", ui: &spiceboxv1alpha1.MCPUIAppToolsSpec{}, tool: "dash_refresh", origin: box, want: channelevents.AppToolCallStatusNotFound},
		{name: "enabled: a read-only app tool runs without an approval", ui: on, tool: "dash_refresh", origin: box, want: channelevents.AppToolCallStatusOK},
		{name: "a tool the model can see is refused", ui: on, tool: "dash_show", origin: box, want: channelevents.AppToolCallStatusNotFound},
		{name: "another server's tool is refused", ui: on, tool: "billing_charge", origin: box, want: channelevents.AppToolCallStatusNotFound},
		{name: "a widget from an MCPServer with the toolbox's name is refused", ui: on, tool: "dash_refresh", origin: "mcpserver/dash-box", want: channelevents.AppToolCallStatusNotFound},
		{name: "a widget from an MCPServer with the toolbox's prefix is refused", ui: on, tool: "dash_refresh", origin: "mcpserver/dash", want: channelevents.AppToolCallStatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, llm := bootSidecar(t, dashToolbox(t, dashServer(t, "fresh"), tc.ui), billing)
			require.Len(t, llm, 1, "only the model's tool is offered to the model")
			assert.Equal(t, "dash_show", llm[0].Name())

			resp := l.HandleAppToolCall(memory.WithSystemApproval(context.Background(), "test"), &fakeInteract{allow: true}, "default", "disp",
				widgetCallEnvelope(t, tc.tool, "user:viewer", tc.origin, json.RawMessage(`{}`)))
			assert.Equal(t, tc.want, resp.Status, "message: %s", resp.Message)
			if tc.want == channelevents.AppToolCallStatusOK {
				assert.Contains(t, string(resp.Result), "fresh", "the sidecar itself must have answered")
			}
			assert.Zero(t, billing.executed(), "no case may reach the other server's tool")
		})
	}
}

// The origin recorded on a sidecar's widget is what its later calls are checked
// against, so the two must be the same string.
func TestSidecarWidget_CarriesTheToolboxOrigin(t *testing.T) {
	l, llm := bootSidecar(t, dashToolbox(t, dashServer(t, "fresh"), &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true}))
	res, err := llm[0].Execute(context.Background(), json.RawMessage(`{"operation_id":"op","_reason":"test","args":{}}`), &tool.SessionContext{})
	require.NoError(t, err)
	require.NotNil(t, res.UIResource, "content: %s", res.Content)
	assert.Equal(t, "sidecartoolbox/dash-box", res.UIResource.Origin)
	assert.Equal(t, res.UIResource.Origin, appToolOriginOf(l.AppTools["dash_refresh"]))
}

func TestSidecarAppTools_PerMinuteLimit(t *testing.T) {
	two := int32(2)
	l, _ := bootSidecar(t, dashToolbox(t, dashServer(t, "fresh"), &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true, MaxCallsPerMin: &two}))
	var got []string
	for range 3 {
		got = append(got, l.HandleAppToolCall(memory.WithSystemApproval(context.Background(), "test"), &fakeInteract{allow: true}, "default", "disp",
			widgetCallEnvelope(t, "dash_refresh", "user:viewer", "sidecartoolbox/dash-box", json.RawMessage(`{}`))).Status)
	}
	assert.Equal(t, []string{
		channelevents.AppToolCallStatusOK, channelevents.AppToolCallStatusOK, channelevents.AppToolCallStatusRateLimited,
	}, got)
}

// A toolbox and an MCPServer can be referenced under one prefix, which gives
// two tools one name. Neither may be registered: the grant cannot say which.
func TestSidecarAppTools_NameClashRegistersNeither(t *testing.T) {
	clash := &fakeAppTool{name: "dash_refresh", origin: "mcpserver/dash-box"}
	l, _ := bootSidecar(t, dashToolbox(t, dashServer(t, "fresh"), &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true}), clash)
	assert.Empty(t, l.AppTools)
}

// A separate-pod sidecar can move to a new pod mid-session. Its app tools must
// follow, and a refresh must not add one the grant did not register at boot.
func TestRefreshAppTools(t *testing.T) {
	on := &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true}
	l, _ := bootSidecar(t, dashToolbox(t, dashServer(t, "old pod"), on))
	moved, _ := bootSidecar(t, dashToolbox(t, dashServer(t, "new pod"), on))

	l.refreshAppTools([]tool.Tool{
		moved.AppTools["dash_refresh"],
		&fakeAppTool{name: "dash_publish", origin: "sidecartoolbox/dash-box"},
	})
	assert.NotContains(t, l.AppTools, "dash_publish", "a refresh cannot widen the grant")
	l.refreshAppTools([]tool.Tool{&fakeAppTool{name: "dash_refresh", origin: "mcpserver/dash-box"}})

	resp := l.HandleAppToolCall(memory.WithSystemApproval(context.Background(), "test"), &fakeInteract{allow: true}, "default", "disp",
		widgetCallEnvelope(t, "dash_refresh", "user:viewer", "sidecartoolbox/dash-box", json.RawMessage(`{}`)))
	require.Equal(t, channelevents.AppToolCallStatusOK, resp.Status, resp.Message)
	assert.Contains(t, string(resp.Result), "new pod")
}

// An origin whose CR sets no limit must still have one: a viewer's clicks reach
// its upstream directly.
func TestAppToolSources_EveryEnabledOriginHasALimit(t *testing.T) {
	ten := int32(10)
	for _, tc := range []struct {
		name string
		ui   *spiceboxv1alpha1.MCPUIAppToolsSpec
		want int32 // 0: not listed
	}{
		{name: "limit set: used", ui: &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true, MaxCallsPerMin: &ten}, want: 10},
		{name: "limit unset: the default", ui: &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true}, want: spiceboxv1alpha1.DefaultAppToolCallsPerMin},
		{name: "app tools off: none, as nothing can be called", ui: &spiceboxv1alpha1.MCPUIAppToolsSpec{}},
		{name: "no stanza: none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s AppToolSources
			cr := &spiceboxv1alpha1.MCPServer{}
			cr.Name, cr.Spec.MCPUIAppTools = "srv", tc.ui
			s.AddMCPServer(cr, nil)
			s.AddSidecar(spiceboxv1alpha1.ResolvedSidecarToolbox{Name: "box", Ref: "box", Spec: spiceboxv1alpha1.SidecarToolboxSpec{MCPUIAppTools: tc.ui}}, nil)
			want := map[string]int32{"mcpserver/srv": tc.want, "sidecartoolbox/box": tc.want}
			if tc.want == 0 {
				want = nil
			}
			assert.Equal(t, want, s.CallsPerMin)
		})
	}
}

// The default as a viewer meets it: a minute's calls go through, the next is refused.
func TestSidecarAppTools_DefaultLimit(t *testing.T) {
	var apps AppToolSources
	apps.AddSidecar(dashToolbox(t, dashServer(t, "fresh"), &spiceboxv1alpha1.MCPUIAppToolsSpec{Enabled: true}), nil)
	now := time.Now()
	lim := NewAppToolRateLimiter(apps.CallsPerMin, func() time.Time { return now })
	for i := range spiceboxv1alpha1.DefaultAppToolCallsPerMin {
		require.True(t, lim.Allow("sidecartoolbox/dash-box"), "call %d", i+1)
	}
	assert.False(t, lim.Allow("sidecartoolbox/dash-box"))
	now = now.Add(time.Second)
	assert.True(t, lim.Allow("sidecartoolbox/dash-box"), "the allowance refills")
}
