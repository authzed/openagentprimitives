package memtest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
)

// CheckContentProjection is the shared contract for Query.OmitContentKeys and
// CrossScopeQuery.OmitContentKeys, run by each backend's own tests against a
// fresh, empty b: the named keys are absent from what comes back and every
// other key is intact, matching is unaffected (a FieldEquals on an omitted
// key still selects by its stored value), and the stored entry is untouched.
func CheckContentProjection(t *testing.T, b memory.Backend) {
	t.Helper()
	ctx := context.Background()
	scope := memory.Scope{Kind: "resource", ID: "dossier:projection"}
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	contents := []string{
		`{"name":"lore","revision":1,"text":"a large text","summary":"s"}`,
		`{"name":"notes","revision":2,"text":"another text","summary":"t"}`,
	}
	for i, content := range contents {
		require.NoError(t, b.Put(ctx, memory.Entry{
			Scope: scope, Kind: "projection_test", ID: []string{"p-1", "p-2"}[i],
			CreatedAt: at.Add(time.Duration(i) * time.Minute), Content: json.RawMessage(content),
		}))
	}

	decode := func(t *testing.T, e memory.Entry) map[string]any {
		t.Helper()
		var m map[string]any
		require.NoError(t, json.Unmarshal(e.Content, &m), "projected content is still a JSON object")
		return m
	}

	t.Run("Query: omitted keys are absent and the rest is intact", func(t *testing.T) {
		res, err := b.Query(ctx, memory.Query{Scope: scope, Kinds: []string{"projection_test"},
			OrderBy: memory.OrderBy{Field: "createdAt"}, OmitContentKeys: []string{"text"}})
		require.NoError(t, err)
		require.Len(t, res.Entries, 2)
		first := decode(t, res.Entries[0])
		assert.NotContains(t, first, "text")
		assert.Equal(t, "lore", first["name"])
		assert.EqualValues(t, 1, first["revision"])
		assert.Equal(t, "s", first["summary"])
		assert.Equal(t, "p-1", res.Entries[0].ID)
		assert.True(t, at.Equal(res.Entries[0].CreatedAt))
	})

	t.Run("Query: an omitted key still filters by its stored value", func(t *testing.T) {
		res, err := b.Query(ctx, memory.Query{Scope: scope, Kinds: []string{"projection_test"},
			FieldEquals:     []memory.FieldFilter{{Path: "text", Value: "another text"}},
			OmitContentKeys: []string{"text"}})
		require.NoError(t, err)
		require.Len(t, res.Entries, 1)
		assert.Equal(t, "p-2", res.Entries[0].ID)
		assert.NotContains(t, decode(t, res.Entries[0]), "text")
	})

	t.Run("Query without a projection, and Get, still return the stored text", func(t *testing.T) {
		res, err := b.Query(ctx, memory.Query{Scope: scope, Kinds: []string{"projection_test"}, IDs: []string{"p-1"}})
		require.NoError(t, err)
		require.Len(t, res.Entries, 1)
		assert.Equal(t, "a large text", decode(t, res.Entries[0])["text"])

		got, found, err := b.Get(ctx, scope, "projection_test", "p-2")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "another text", decode(t, got)["text"])
	})

	t.Run("QueryAllScopes: omitted keys are absent", func(t *testing.T) {
		res, err := b.QueryAllScopes(ctx, memory.CrossScopeQuery{ScopeKind: "resource",
			Kinds: []string{"projection_test"}, OmitContentKeys: []string{"text", "summary"}})
		require.NoError(t, err)
		require.Len(t, res.Entries, 2)
		for _, e := range res.Entries {
			m := decode(t, e)
			assert.NotContains(t, m, "text")
			assert.NotContains(t, m, "summary")
			assert.Contains(t, m, "name")
		}
	})
}
