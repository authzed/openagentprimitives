package documentrevision

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/authzed/openagentprimitives/pkg/memory"
)

func TestRegistered(t *testing.T) {
	k, ok := memory.LookupKind(KindName)
	require.True(t, ok, "document_revision must self-register via init()")
	require.Equal(t, IDPrefix, k.IDPrefix())
}

func TestEntryIDIsDeterministicAndDistinct(t *testing.T) {
	require.Equal(t, EntryID("lore", 3), EntryID("lore", 3))
	require.NotEqual(t, EntryID("lore", 3), EntryID("lore", 4))
	require.NotEqual(t, EntryID("lore", 3), EntryID("notes", 3))
	require.True(t, strings.HasPrefix(EntryID("lore", 3), IDPrefix))
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"lore", "a", "repo-rules_2", strings.Repeat("a", 63)} {
		require.NoError(t, ValidName(ok), ok)
	}
	for _, bad := range []string{"", "Lore", "-lore", "a b", "a/b", "a:b", strings.Repeat("a", 64)} {
		require.Error(t, ValidName(bad), bad)
	}
}

func TestValidateRefusesOversizeBlankAndRevisionZero(t *testing.T) {
	base := Content{Name: "lore", Revision: 1, Text: "x"}
	require.NoError(t, Validate(base))
	big := base
	big.Text = strings.Repeat("x", MaxTextBytes+1)
	require.Error(t, Validate(big))
	blank := base
	blank.Text = "  \n"
	require.Error(t, Validate(blank))
	zero := base
	zero.Revision = 0
	require.Error(t, Validate(zero))
}

func TestValidateBoundsSummary(t *testing.T) {
	c := Content{Name: "lore", Revision: 1, Text: "x", Summary: strings.Repeat("s", MaxSummaryBytes)}
	require.NoError(t, Validate(c), "a summary at the limit is fine")
	c.Summary += "s"
	require.Error(t, Validate(c), "a summary over the limit is refused")
}

func TestKindIsAppendOnlySessionWritten(t *testing.T) {
	require.True(t, Kind{}.Retention().AppendOnly)
	require.Equal(t, memory.SessionWritten, Kind{}.WriteAuthority())
}

func TestNewEntryRoundTrips(t *testing.T) {
	c := Content{Name: "lore", Revision: 2, Text: "body", Summary: "s", Author: Author{Session: "default/s1", AgentClass: "learner", Subject: "user:a@b.c"}}
	e, err := NewEntry(c)
	require.NoError(t, err)
	require.Equal(t, KindName, e.Kind)
	require.Equal(t, EntryID("lore", 2), e.ID)
	require.False(t, e.CreatedAt.IsZero())
	got, err := Decode(e)
	require.NoError(t, err)
	require.Equal(t, c, got)
}

func TestNewEntryRefusesInvalidContent(t *testing.T) {
	_, err := NewEntry(Content{Name: "Bad", Revision: 1, Text: "x"})
	require.Error(t, err)
}

func TestDecodeRefusesOtherKind(t *testing.T) {
	_, err := Decode(memory.Entry{Kind: "observation", ID: "obs-1"})
	require.Error(t, err)
}

func TestKindIsExcludedFromSearchButSessionReadable(t *testing.T) {
	require.True(t, memory.KindExcludedFromSearch(KindName))
	require.Contains(t, memory.SearchExcludedKinds(), KindName)
	require.True(t, memory.SessionMayRead(KindName), "excluded from search, not from reads")
}

// TextKey is what a listing names to leave the text out, so it has to be the
// key the text is actually stored under: a stale name would project nothing
// away and every listing would read the text again.
func TestTextKeyIsTheStoredTextKey(t *testing.T) {
	require.Contains(t, memory.ContentKeys(Kind{}.ContentSchema()), TextKey)
	require.True(t, memory.ValidContentKey(TextKey))

	e, err := NewEntry(Content{Name: "lore", Revision: 1, Text: "the text", Summary: "s"})
	require.NoError(t, err)
	e.Content = memory.StripContentKeys(e.Content, []string{TextKey})
	c, err := Decode(e)
	require.NoError(t, err)
	require.Empty(t, c.Text)
	require.Equal(t, "lore", c.Name)
	require.Equal(t, "s", c.Summary)
}
