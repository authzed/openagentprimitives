package browser

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A review whose call never runs is never taken; the record must still stay
// bounded, dropping the oldest first, while a fresh review is still found.
func TestReviewState_BoundsReviewsWhoseCallNeverRan(t *testing.T) {
	var r reviewState
	r.require()
	for i := 0; i < maxPendingReviews+10; i++ {
		r.expect(fmt.Sprintf("call-%d", i), ActionFacts{Op: "click", Text: fmt.Sprintf("t%d", i)})
	}
	assert.Len(t, r.expected, maxPendingReviews)

	for i := 0; i < 10; i++ {
		_, ok, required := r.take(fmt.Sprintf("call-%d", i))
		assert.False(t, ok, "the oldest reviews are dropped first")
		assert.True(t, required)
	}
	last := fmt.Sprintf("call-%d", maxPendingReviews+9)
	f, ok, _ := r.take(last)
	require.True(t, ok, "the newest review is kept")
	assert.Equal(t, fmt.Sprintf("t%d", maxPendingReviews+9), f.Text)
	_, ok, _ = r.take(last)
	assert.False(t, ok, "a review is good for one call only")
}
