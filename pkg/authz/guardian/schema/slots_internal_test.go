package schema

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// view_document is an audience permission exactly as view_memory is, and it
// does not end in `_memory`, so the suffix rule alone would have let a slot
// compose over it. write_document is its write side and must stay slottable.
func TestViewDocumentIsNotSlottable(t *testing.T) {
	require.False(t, isSlottableMemoryPermission("view_document"))
	require.True(t, isSlottableMemoryPermission("write_document"))
	require.True(t, IsMemoryAudiencePermission("view_document"))
	require.False(t, IsMemoryAudiencePermission("write_document"))

	// Existing behaviour, unchanged.
	require.False(t, isSlottableMemoryPermission("view_memory"))
	require.True(t, isSlottableMemoryPermission("write_memory"))
	require.True(t, isSlottableMemoryPermission("read"))
	require.False(t, IsMemoryAudiencePermission("read"))
}
