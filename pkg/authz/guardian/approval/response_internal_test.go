package approval

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An answer that arrives after its decision was already handed to the waiter
// (the grace ran out first) has nothing to join and is dropped at once: it is
// never stored, not even until the await ends.
func TestDeliverResponse_AfterTheDecisionWasDeliveredIsNeverStored(t *testing.T) {
	o := New()
	o.SetResponseGrace(time.Hour)
	ch := make(chan Decision, 1)
	o.mu.Lock()
	o.pending["req-late"] = ch
	o.mu.Unlock()

	o.DeliverDecision("req-late", Decision{Approved: true, ResponseSupplied: true})
	o.releaseHeld("req-late") // the grace ran out; the decision goes without its answer
	require.Len(t, ch, 1)

	o.DeliverResponse("req-late", "LATE-CODE")
	o.mu.Lock()
	_, stored := o.responses["req-late"]
	o.mu.Unlock()
	assert.False(t, stored, "a late answer must not be kept")
}
