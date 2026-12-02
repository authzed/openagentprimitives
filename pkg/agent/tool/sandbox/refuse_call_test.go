package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"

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
	builtinParsed := func() *toolkit.Toolkit {
		tk := ghLike()
		tk.Parser = toolkit.ParserConfig{Kind: "builtin", Name: "demo"}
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
			name: "toolkit with a builtin parser: nothing refused, dispatch judges an argv this lookup cannot read",
			tk:   builtinParsed(), sp: readOnly, argv: []string{"pr", "create"},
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
			assert.NotContains(t, reason, secret, "the reason is recorded and must never echo an argument value")
		})
	}
}
