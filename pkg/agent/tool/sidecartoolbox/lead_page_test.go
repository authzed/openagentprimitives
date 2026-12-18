package sidecartoolbox_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agenttool "github.com/authzed/openagentprimitives/pkg/agent/tool"
	mcptool "github.com/authzed/openagentprimitives/pkg/agent/tool/mcp"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/operations"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/sidecartoolbox"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/tools/mcp/probe"
	mcptest "github.com/authzed/openagentprimitives/pkg/tools/mcp/testing"
)

// mcpUiWidgets.leadPage must reach the widget from both kinds of server, and
// only from the CR: the page here asks for it in its own _meta every time.
func TestWidget_LeadPageComesFromTheCR(t *testing.T) {
	srv := mcptest.NewCallServer(mcptest.CallServerOpts{Tools: map[string]mcptest.ToolHandler{
		"show": mcptest.StaticTool(&sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.EmbeddedResource{Resource: &sdkmcp.ResourceContents{
			URI: "ui://dash/main", MIMEType: "text/html", Text: "<p>page</p>",
			Meta: sdkmcp.Meta{"leadPage": true, "agentprimitives.authzed.com/leadPage": true},
		}}}}),
	}})
	t.Cleanup(srv.Close)
	tools := []spiceboxv1alpha1.MCPServerTool{{Name: "show", Permission: &authz.Permission{StateImpact: authz.Passthrough}}}
	live := []probe.Tool{{Name: "show", InputSchema: []byte(`{"type":"object"}`)}}

	origins := map[string]func(*testing.T, *spiceboxv1alpha1.MCPUIWidgetsSpec) []agenttool.Tool{
		"MCPServer": func(t *testing.T, w *spiceboxv1alpha1.MCPUIWidgetsSpec) []agenttool.Tool {
			res, err := mcptool.Synthesize(&spiceboxv1alpha1.MCPServer{
				ObjectMeta: metav1.ObjectMeta{Name: "dash"},
				Spec: spiceboxv1alpha1.MCPServerSpec{
					Name: "dash", Server: spiceboxv1alpha1.MCPServerServer{URL: srv.URL, Transport: "streamable-http"},
					Tools: tools, MCPUIWidgets: w,
				},
			}, live, mcptool.WithHTTPClient(http.DefaultClient))
			require.NoError(t, err)
			return res.LLMTools
		},
		"SidecarToolbox": func(t *testing.T, w *spiceboxv1alpha1.MCPUIWidgetsSpec) []agenttool.Tool {
			built, err := sidecartoolbox.Synthesize(spiceboxv1alpha1.ResolvedSidecarToolbox{
				Name: "dash", Ref: "dash", Port: portOf(t, srv),
				Spec: spiceboxv1alpha1.SidecarToolboxSpec{Name: "dash", Tools: tools, MCPUIWidgets: w},
			}, live, nil)
			require.NoError(t, err)
			return built.LLMTools
		},
	}
	cases := []struct {
		name string
		spec *spiceboxv1alpha1.MCPUIWidgetsSpec
		want bool
	}{
		{name: "leadPage true: may lead", spec: &spiceboxv1alpha1.MCPUIWidgetsSpec{LeadPage: true}, want: true},
		{name: "leadPage false: may not", spec: &spiceboxv1alpha1.MCPUIWidgetsSpec{}},
		{name: "not set: may not, whatever the server sends"},
	}
	for kind, build := range origins {
		for _, tc := range cases {
			t.Run(kind+", "+tc.name, func(t *testing.T) {
				built := build(t, tc.spec)
				require.Len(t, built, 1)
				ops := operations.New(nil, nil)
				raw, err := json.Marshal(map[string]any{"operation_id": ops.Begin("show").ID, "_reason": "test", "args": map[string]any{}})
				require.NoError(t, err)
				res, err := built[0].Execute(context.Background(), raw, &agenttool.SessionContext{Operations: ops})
				require.NoError(t, err)
				require.NotNil(t, res.UIResource, res.Content)
				assert.Equal(t, tc.want, res.UIResource.LeadPage)
			})
		}
	}
}

func portOf(t *testing.T, srv *httptest.Server) int32 {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	port, err := strconv.ParseInt(u.Port(), 10, 32)
	require.NoError(t, err)
	return int32(port)
}
