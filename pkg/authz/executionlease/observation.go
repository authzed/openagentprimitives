package executionlease

// AuthorityObservation is a historical diagnostic, never an authorization input.
type AuthorityObservation struct {
	At    ClockReading
	Valid bool
}

// ObserveAuthority samples while holding the verifier lock. The high-water
// floor applies only to this local reading; observation never advances authority.
func (v *Verifier) ObserveAuthority() AuthorityObservation {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := v.now()
	if n.Monotonic < v.highWater {
		n.Monotonic = v.highWater
	}
	return AuthorityObservation{At: n, Valid: !v.revoked && n.Monotonic < v.deadline && n.Monotonic < v.absoluteMonotonic}
}
