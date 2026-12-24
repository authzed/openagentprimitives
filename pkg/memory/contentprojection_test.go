package memory_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
)

func TestStripContentKeys(t *testing.T) {
	cases := []struct {
		name    string
		content string
		keys    []string
		want    string
	}{
		{name: "named keys are removed", content: `{"a":1,"text":"x","b":"y"}`, keys: []string{"text", "b"}, want: `{"a":1}`},
		{name: "no key named leaves content alone", content: `{"a":1}`, keys: nil, want: `{"a":1}`},
		{name: "a key not present leaves content byte-identical", content: `{ "a": 1 }`, keys: []string{"text"}, want: `{ "a": 1 }`},
		{name: "a non-object is returned unchanged", content: `[1,2]`, keys: []string{"text"}, want: `[1,2]`},
		{name: "nested keys of the same name are not touched", content: `{"o":{"text":"x"}}`, keys: []string{"text"}, want: `{"o":{"text":"x"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := memory.StripContentKeys(json.RawMessage(tc.content), tc.keys)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

// A projection key is rendered into a JSON path by the SQL backends, so the
// facade refuses anything but a plain key, as a caller error.
func TestQueryRefusesAProjectionKeyThatIsNotAPlainKey(t *testing.T) {
	m := memory.NewLocal(inmem.NewBackend())
	ctx := memory.WithSystemApproval(context.Background(), "test")
	scope := memory.Scope{Kind: "session", ID: "ns/a"}

	for _, key := range []string{"a.b", "", "$.text", `te"xt`, "a[0]"} {
		_, err := m.Query(ctx, memory.Query{Scope: scope, OmitContentKeys: []string{key}})
		require.ErrorIs(t, err, memory.ErrInvalidQuery, "key %q", key)
		_, err = m.QueryAllScopes(ctx, memory.CrossScopeQuery{ScopeKind: "session", Kinds: []string{"k"}, OmitContentKeys: []string{key}})
		require.ErrorIs(t, err, memory.ErrInvalidQuery, "key %q", key)
	}
	_, err := m.Query(ctx, memory.Query{Scope: scope, OmitContentKeys: []string{"text", "summary_2"}})
	require.NoError(t, err)
}
