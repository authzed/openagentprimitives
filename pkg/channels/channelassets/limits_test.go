package channelassets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadAtMost(t *testing.T) {
	b, err := ReadAtMost(strings.NewReader("12345"), 5)
	require.NoError(t, err, "exactly the limit is allowed")
	assert.Equal(t, "12345", string(b))

	b, err = ReadAtMost(strings.NewReader("123456"), 5)
	require.ErrorIs(t, err, ErrTooLarge)
	assert.Nil(t, b, "over the limit must return no partial content")
}

// A widget the runner accepts must fit everything downstream of it.
func TestWidgetLimitFitsTheArtifactLimit(t *testing.T) {
	assert.LessOrEqual(t, MaxWidgetBytes, MaxArtifactBytes)
}
