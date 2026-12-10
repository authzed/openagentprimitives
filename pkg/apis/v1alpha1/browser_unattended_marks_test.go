package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnattendedMarkKindOf(t *testing.T) {
	assert.Equal(t, UnattendedMarkedByUser, UnattendedMarkKindOf("alice@example.com"))
	assert.Equal(t, UnattendedMarkedByServiceAccount, UnattendedMarkKindOf("system:serviceaccount:gitops:application-controller"))
	assert.Equal(t, UnattendedMarkedBySystem, UnattendedMarkKindOf("system:node:worker-1"))
}

func TestBrowserUnattendedMarks_RoundTripIsStable(t *testing.T) {
	marks := map[string]BrowserUnattendedMark{
		"b.example.com": {By: "bob@example.com", Kind: UnattendedMarkedByUser},
		"a.example.com": {By: "alice@example.com", Kind: UnattendedMarkedByUser},
	}
	first, err := EncodeBrowserUnattendedMarks(marks)
	require.NoError(t, err)
	second, err := EncodeBrowserUnattendedMarks(marks)
	require.NoError(t, err)
	assert.Equal(t, first, second, "the same marks always encode to the same bytes")

	parsed, err := ParseBrowserUnattendedMarks(map[string]string{AnnotationBrowserUnattendedMarkedBy: first})
	require.NoError(t, err)
	assert.Equal(t, marks, parsed)

	empty, err := EncodeBrowserUnattendedMarks(nil)
	require.NoError(t, err)
	assert.Empty(t, empty, "no marks means no annotation")
}

// The resolved entry carries one row per unattended site, sorted, with no
// MarkedBy for a site nothing recorded: that is what reads as "not recorded".
func TestUnattendedSiteMarks(t *testing.T) {
	spec := BrowserToolboxSpec{Access: BrowserAccess{Sites: []BrowserSite{
		{Host: "z.example.com", Unattended: true},
		{Host: "attended.example.com"},
		{Host: "a.example.com", Unattended: true},
	}}}
	annotations := map[string]string{
		AnnotationBrowserUnattendedMarkedBy: `{"a.example.com":{"by":"alice@example.com","kind":"user"},"attended.example.com":{"by":"stale","kind":"user"}}`,
	}
	assert.Equal(t, []BrowserUnattendedSiteMark{
		{Host: "a.example.com", MarkedBy: "alice@example.com", MarkedByKind: UnattendedMarkedByUser},
		{Host: "z.example.com"},
	}, UnattendedSiteMarks(spec, annotations))

	assert.Equal(t, []BrowserUnattendedSiteMark{{Host: "a.example.com"}, {Host: "z.example.com"}},
		UnattendedSiteMarks(spec, map[string]string{AnnotationBrowserUnattendedMarkedBy: "not json"}),
		"a record that does not parse names nobody")
}
