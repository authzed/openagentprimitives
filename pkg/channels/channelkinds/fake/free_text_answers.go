package fake

import "sync/atomic"

// freeTextAnswers is the process-wide opt-in for SupportsFreeTextAnswer.
// Off by default, so a scenario sees the fake surface as one that renders only
// a card's buttons, as most real surfaces do; a scenario whose person types an
// answer (a sign-in code) turns it on for its own run. The fake decider supplies
// the typed text itself (the bundle's autoApproveCode), so the flag claims no
// surface the harness cannot stand behind.
var freeTextAnswers atomic.Bool

// EnableFreeTextAnswers makes the fake kind declare a free-text answer surface
// for the caller's run and returns the func that restores the default. Call the
// restore in a t.Cleanup: bundles share one process.
//
// Tests only, like EnableDeliverySurfaces.
func EnableFreeTextAnswers() (restore func()) {
	prev := freeTextAnswers.Swap(true)
	return func() { freeTextAnswers.Store(prev) }
}
