package meta_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
)

func listDocuments(t *testing.T, sess *tool.SessionContext, args string) tool.Result {
	t.Helper()
	res, err := meta.NewListDocuments().Execute(context.Background(), json.RawMessage(args), sess)
	require.NoError(t, err)
	return res
}

func TestListDocuments(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.seed(t, "lore", "one", "two")
	pool.seed(t, "glossary", "only")
	pool.seed(t, "notes", "a", "b", "c")

	res := listDocuments(t, documentSession(pool), `{"resource":"dossier:d-1"}`)

	require.False(t, res.IsError, res.Content)
	// Sorted by name, whatever order the backend answered in (the fake
	// answers in map order).
	assert.JSONEq(t, `{"resource":"dossier:d-1","documents":[
		{"name":"glossary","revision":1,"created_at":"2026-12-01T10:00:00Z"},
		{"name":"lore","revision":2,"created_at":"2026-12-01T10:00:01Z"},
		{"name":"notes","revision":3,"created_at":"2026-12-01T10:00:02Z"}
	]}`, res.Content)
	assert.NotContains(t, res.Content, "only", "a listing carries no text")
	assert.False(t, res.Trusted, "names in a pool were written by other sessions")
}

func TestListDocumentsEmptyIsAnEmptyList(t *testing.T) {
	res := listDocuments(t, documentSession(newFakeDocumentPool()), `{"resource":"dossier:d-1"}`)

	require.False(t, res.IsError, res.Content)
	assert.JSONEq(t, `{"resource":"dossier:d-1","documents":[]}`, res.Content)
}

func TestListDocumentsRefusesABadResourceAndSurfacesFailures(t *testing.T) {
	res := listDocuments(t, documentSession(newFakeDocumentPool()), `{"resource":"nope"}`)
	assert.True(t, res.IsError)

	pool := newFakeDocumentPool()
	pool.listErr = errors.New("transport down")
	res = listDocuments(t, documentSession(pool), `{"resource":"dossier:d-1"}`)
	assert.True(t, res.IsError)
	assert.Contains(t, res.Content, "transport down")
	assert.False(t, res.Trusted)
}
