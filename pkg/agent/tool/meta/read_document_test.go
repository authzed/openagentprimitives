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
	"github.com/authzed/openagentprimitives/pkg/memory"
)

func readDocument(t *testing.T, sess *tool.SessionContext, args string) tool.Result {
	t.Helper()
	res, err := meta.NewReadDocument().Execute(context.Background(), json.RawMessage(args), sess)
	require.NoError(t, err)
	return res
}

func TestReadDocumentLatestAndRevision(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.seed(t, "lore", "first body", "second body")
	sess := documentSession(pool)

	latest := readDocument(t, sess, `{"resource":"dossier:d-1","name":"lore"}`)
	require.False(t, latest.IsError, latest.Content)
	assert.JSONEq(t, `{"resource":"dossier:d-1","name":"lore","revision":2,"created_at":"2026-12-01T10:00:01Z","summary":"revision 2","text":"second body"}`, latest.Content)
	assert.False(t, latest.Trusted, "the text is data another session wrote; the content guard must see it")

	first := readDocument(t, sess, `{"resource":"dossier:d-1","name":"lore","revision":1}`)
	require.False(t, first.IsError, first.Content)
	assert.JSONEq(t, `{"resource":"dossier:d-1","name":"lore","revision":1,"created_at":"2026-12-01T10:00:00Z","summary":"revision 1","text":"first body"}`, first.Content)
	assert.False(t, first.Trusted)

	assert.Equal(t, []string{"dossier:d-1/lore@0", "dossier:d-1/lore@1"}, pool.gets,
		"an omitted revision asks for the latest (0); a given one is passed through")
}

func TestReadDocumentMissingIsNotAnError(t *testing.T) {
	pool := newFakeDocumentPool()

	res := readDocument(t, documentSession(pool), `{"resource":"dossier:d-1","name":"lore"}`)

	assert.False(t, res.IsError, "a document nobody has written yet is an answer, not a failure")
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content), &got))
	assert.Equal(t, "dossier:d-1", got["resource"])
	assert.Equal(t, "lore", got["name"])
	assert.Equal(t, false, got["exists"])
	assert.Contains(t, got["note"], "based_on_revision 0")
	assert.NotContains(t, got, "text")
}

func TestReadDocumentMissingRevisionNamesIt(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.seed(t, "lore", "one")

	res := readDocument(t, documentSession(pool), `{"resource":"dossier:d-1","name":"lore","revision":4}`)

	assert.False(t, res.IsError)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content), &got))
	assert.Equal(t, false, got["exists"])
	assert.EqualValues(t, 4, got["revision"])
	assert.Contains(t, got["note"], "revision 4")
}

func TestReadDocumentRefusesBadArguments(t *testing.T) {
	for name, args := range map[string]string{
		"bad name":         `{"resource":"dossier:d-1","name":"a/b"}`,
		"negative":         `{"resource":"dossier:d-1","name":"lore","revision":-1}`,
		"bad resource ref": `{"resource":"dossier:a:b","name":"lore"}`,
		"not JSON":         `[`,
	} {
		t.Run(name, func(t *testing.T) {
			pool := newFakeDocumentPool()
			res := readDocument(t, documentSession(pool), args)
			assert.True(t, res.IsError)
			assert.Empty(t, pool.gets, "a refused call must not reach the read path")
		})
	}
}

func TestReadDocumentSurfacesAReadFailure(t *testing.T) {
	pool := newFakeDocumentPool()
	pool.getErr = errors.New("upstream said <b>no</b>")

	res := readDocument(t, documentSession(pool), `{"resource":"dossier:d-1","name":"lore"}`)

	assert.True(t, res.IsError)
	assert.Contains(t, res.Content, "upstream said")
	assert.False(t, res.Trusted, "a non-sentinel error's text is not platform-authored")

	pool.getErr = memory.ErrMissingApproval
	res = readDocument(t, documentSession(pool), `{"resource":"dossier:d-1","name":"lore"}`)
	assert.True(t, res.IsError)
	assert.True(t, res.Trusted, "a memory sentinel is platform-authored")
}
