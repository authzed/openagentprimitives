package sandbox

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/authz"
	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/spec"
	"github.com/authzed/openagentprimitives/pkg/tools/toolspec/toolkit"
)

// TestSandboxTool_RefuseCall pins which calls a sandbox tool reports as
// undispatchable: exactly the ones its toolspec makes the validator refuse
// whoever is asking. PermissionForCall resolves a permission for every one of
// these argvs, so without the refusal the authorization hook would check — and
// could ask a human to approve — a call that can never run.
func TestSandboxTool_RefuseCall(t *testing.T) {
	const secret = "tok-do-not-echo"
	readOnly := &spec.Spec{Name: "gh-readonly", AllowSubcommands: []string{"pr view", "repo clone"}}
	// A CLI that also runs with no subcommand: the bare binary is a subcommand
	// with an empty path, and it is what an argv naming nothing else selects.
	withBareCommand := func() *toolkit.Toolkit {
		tk := ghLike()
		tk.Subcommands = append(tk.Subcommands, toolkit.Subcommand{Path: nil})
		return tk
	}

	cases := []struct {
		name        string
		tk          *toolkit.Toolkit
		sp          *spec.Spec
		argv        []string
		wantRefused bool
		wantNaming  []string
	}{
		{
			name: "allowed subcommand: not refused",
			tk:   ghLike(), sp: readOnly, argv: []string{"pr", "view", "123"},
		},
		{
			name: "allowed subcommand with no permission of its own: not refused, it inherits the toolkit default",
			tk:   ghLike(), sp: readOnly, argv: []string{"repo", "clone", "demo-org/demo-repo"},
		},
		{
			name: "subcommand the toolspec excludes: refused, naming the subcommand and the toolspec",
			tk:   ghLike(), sp: readOnly, argv: []string{"pr", "create", "--title", secret},
			wantRefused: true, wantNaming: []string{`"pr create"`, `"gh-readonly"`, "allowSubcommands"},
		},
		{
			name: "argv naming no subcommand: refused, it would otherwise resolve to the toolkit default",
			tk:   ghLike(), sp: readOnly, argv: []string{"nonsense", secret},
			wantRefused: true, wantNaming: []string{"no subcommand of gh"},
		},
		{
			name: "empty argv: refused",
			tk:   ghLike(), sp: readOnly, argv: nil,
			wantRefused: true, wantNaming: []string{"no subcommand of gh"},
		},
		{
			name: "toolspec with an empty allow list: every subcommand refused",
			tk:   ghLike(), sp: &spec.Spec{Name: "gh-none", AllowSubcommands: []string{}}, argv: []string{"pr", "view"},
			wantRefused: true, wantNaming: []string{`"pr view"`, `"gh-none"`},
		},
		{
			name: "no toolspec at all: nothing refused, there is no narrowing to speak for",
			tk:   ghLike(), sp: nil, argv: []string{"pr", "create"},
		},
		{
			name: "bare command the toolspec excludes: refused, named as the bare command rather than an empty subcommand",
			tk:   withBareCommand(), sp: readOnly, argv: nil,
			wantRefused: true, wantNaming: []string{"subcommand (bare command) of gh", `"gh-readonly"`, "allowSubcommands"},
		},
		{
			name: "bare command the toolspec allows: not refused",
			tk:   withBareCommand(), sp: &spec.Spec{Name: "gh-bare", AllowSubcommands: []string{""}}, argv: nil,
		},
		{
			name: "no toolkit: nothing refused",
			tk:   nil, sp: readOnly, argv: []string{"pr", "create"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl := NewSandboxTool(SandboxOpts{BundleName: "gitlike", Suffix: "gh", Toolkit: tc.tk, Spec: tc.sp})

			reason, refused := tl.RefuseCall(map[string]any{"args": toAny(tc.argv)})

			assert.Equal(t, tc.wantRefused, refused, "reason=%s", reason)
			if !tc.wantRefused {
				assert.Empty(t, reason)
				return
			}
			for _, want := range tc.wantNaming {
				assert.Contains(t, reason, want)
			}
			assert.Contains(t, reason, "gitlike_gh", "the reason must name the tool")
			assert.NotContains(t, reason, `""`, "an empty subcommand path must never be shown as an empty quoted string")
			assert.NotContains(t, reason, secret, "the reason is recorded and must never echo an argument value")
		})
	}
}

// TestSandboxTool_RefuseCall_BuiltinParserToolkitIsNotNarrowed pins a documented
// gap, not a feature (see RefuseCall): for a toolkit whose parser.kind is
// builtin, RefuseCall stands aside, so a call to a subcommand the toolspec
// excludes is NOT refused ahead of the gates, and PermissionForCall still
// hands them that subcommand's own check. The same argv against the same
// toolkit with a declarative parser is refused.
//
// No builtin parser is registered, so no call to such a toolkit can succeed.
// Registering one means teaching the parser abstraction to say which
// subcommand an argv selects, and this test changing with it — it must not go
// on passing by accident once the refusal can speak for a builtin parser.
func TestSandboxTool_RefuseCall_BuiltinParserToolkitIsNotNarrowed(t *testing.T) {
	readOnly := &spec.Spec{Name: "gh-readonly", AllowSubcommands: []string{"pr view", "repo clone"}}
	withParser := func(kind, name string) *toolkit.Toolkit {
		tk := ghLike()
		tk.Parser = toolkit.ParserConfig{Kind: kind, Name: name}
		return tk
	}

	cases := []struct {
		name        string
		tk          *toolkit.Toolkit
		argv        []string
		wantRefused bool
	}{
		{
			name: "builtin parser, subcommand the toolspec excludes: not refused, it goes on to the gates",
			tk:   withParser("builtin", "demo"), argv: []string{"pr", "create"},
		},
		{
			name: "builtin parser, argv the declarative lookup matches to no subcommand: not refused, that lookup cannot speak for it",
			tk:   withParser("builtin", "demo"), argv: []string{"nonsense"},
		},
		{
			name: "declarative parser, subcommand the toolspec excludes: refused",
			tk:   withParser("declarative", ""), argv: []string{"pr", "create"},
			wantRefused: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tl := NewSandboxTool(SandboxOpts{BundleName: "gitlike", Suffix: "gh", Toolkit: tc.tk, Spec: readOnly})
			args := map[string]any{"args": toAny(tc.argv)}

			reason, refused := tl.RefuseCall(args)

			assert.Equal(t, tc.wantRefused, refused, "reason=%s", reason)
			if !tc.wantRefused {
				assert.Empty(t, reason)
			}
		})
	}

	// What "not narrowed" costs: the excluded subcommand's own check is what
	// the plan gate and tool-call authorization are handed for the call.
	tl := NewSandboxTool(SandboxOpts{BundleName: "gitlike", Suffix: "gh", Toolkit: withParser("builtin", "demo"), Spec: readOnly})
	perm, ok := tl.PermissionForCall(map[string]any{"args": toAny([]string{"pr", "create"})})
	require.True(t, ok)
	require.NotNil(t, perm.Check)
	assert.Equal(t, authz.External, perm.StateImpact)
	assert.Equal(t, "github_repo", perm.Check.ResourceType)
	assert.Equal(t, "write", perm.Check.Permission)
}

// TestSandboxTool_ExecuteRefusesArgumentsThatDoNotDecode pins what the
// undispatchable_call hook relies on when it stands aside for arguments it
// cannot read: the sandbox tool decodes the same bytes itself when it executes
// and refuses them, on both the sync and the streaming path, before it touches
// the session or the cluster. That is the only thing stopping such a call
// under toolCalls.mode disabled, where tool-call authorization is not
// registered to deny it.
//
// Each input is one the hook cannot decode into the map it reads arguments
// from, which the test asserts rather than assumes.
func TestSandboxTool_ExecuteRefusesArgumentsThatDoNotDecode(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "broken JSON: refused as invalid arguments", raw: `{not json`},
		{name: "a JSON array: refused as invalid arguments", raw: `["pr","view"]`},
		{name: "a JSON string: refused as invalid arguments", raw: `"pr view"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(tc.raw)
			var asTheHookReadsIt map[string]any
			require.Error(t, json.Unmarshal(raw, &asTheHookReadsIt), "fixture must be unreadable to the hook")

			tl := NewSandboxTool(SandboxOpts{BundleName: "gitlike", Suffix: "gh", Toolkit: ghLike()})

			// A nil session: reaching past the decode would return an error
			// rather than a result, so a result proves the decode refused first.
			res, err := tl.ExecuteWithIDs(context.Background(), raw, nil, IDs{})
			require.NoError(t, err)
			assert.True(t, res.IsError, "sync path")
			assert.Contains(t, res.Content, "invalid arguments", "sync path")

			res, err = tl.executeStreaming(context.Background(), raw, nil, IDs{}, InteractiveHooks{})
			require.NoError(t, err)
			assert.True(t, res.IsError, "streaming path")
			assert.Contains(t, res.Content, "invalid arguments", "streaming path")
		})
	}
}
