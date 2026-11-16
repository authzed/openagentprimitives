package executionlease

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"sync"
	"time"
)

// Verifier is bound once to trusted installation identity, issuer key and attempt.
// A host restart must destroy guests; restoring this in-memory verifier cannot
// resume execution. Revoke is irreversible. The broker persists its revoke latch.
type Verifier struct {
	mu                   sync.Mutex
	scope                Scope
	key                  ed25519.PublicKey
	absolute             time.Time
	now                  func() ClockReading
	highWater            time.Duration
	absoluteMonotonic    time.Duration
	challenge            string
	started              time.Duration
	deadline             time.Duration
	generation, sequence uint64
	revoked              bool
}

// ClockReading separates wall timestamps used by signed claims from elapsed
// monotonic time used by host deadlines. Monotonic must never be wall-derived.
type ClockReading struct {
	Wall      time.Time
	Monotonic time.Duration
}

func NewVerifier(scope Scope, key ed25519.PublicKey, absolute time.Time, now func() time.Time) *Verifier {
	if now == nil {
		now = time.Now
	}
	origin := now()
	return NewVerifierWithClock(scope, key, absolute, func() ClockReading {
		n := now()
		return ClockReading{Wall: n.Round(0), Monotonic: n.Sub(origin)}
	})
}

// NewVerifierWithClock pins the absolute monotonic deadline once, before any
// guest operation. Clock injection must preserve independent wall/elapsed axes.
func NewVerifierWithClock(scope Scope, key ed25519.PublicKey, absolute time.Time, now func() ClockReading) *Verifier {
	initial := now()
	return &Verifier{scope: scope, key: append(ed25519.PublicKey(nil), key...), absolute: absolute.Round(0), now: now, highWater: initial.Monotonic, absoluteMonotonic: initial.Monotonic + absolute.Sub(initial.Wall)}
}
func (v *Verifier) clock() ClockReading {
	n := v.now()
	if n.Monotonic < v.highWater {
		n.Monotonic = v.highWater
	} else {
		v.highWater = n.Monotonic
	}
	return n
}
func (v *Verifier) Challenge() (RenewalRequest, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := v.clock()
	if v.revoked || n.Monotonic >= v.absoluteMonotonic {
		return RenewalRequest{}, fmt.Errorf("execution expired or revoked")
	}
	if err := v.scope.Validate(); err != nil {
		return RenewalRequest{}, err
	}
	v.challenge = uuid.NewString()
	v.started = n.Monotonic
	return RenewalRequest{Scope: v.scope, Nonce: v.challenge, AbsoluteExpiry: v.absolute}, nil
}
func (v *Verifier) Accept(ctx context.Context, g Grant) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	n := v.clock()
	if v.revoked || v.challenge == "" || n.Monotonic >= v.started+MaxValidity {
		return fmt.Errorf("revoked, missing or expired challenge")
	}
	signed, err := jose.ParseSigned(g.Signed, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		return err
	}
	data, err := signed.Verify(v.key)
	if err != nil {
		return err
	}
	var c Claims
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	if c.Scope != v.scope || c.Nonce != v.challenge || !c.AbsoluteExpiry.Equal(v.absolute) {
		return fmt.Errorf("execution scope or challenge mismatch")
	}
	if c.Generation == 0 || c.Generation < v.generation || c.Sequence <= v.sequence {
		return fmt.Errorf("stale authority generation or sequence")
	}
	// Preserve the exact predicates and order. Only authenticated, scope-bound
	// claims reach these bounded diagnostics; never include the grant or nonce.
	if c.IssuedAt.After(n.Wall) {
		return grantTimeError("future-issued", c, n, v.started)
	}
	if !c.ExpiresAt.After(c.IssuedAt) {
		return grantTimeError("nonpositive-lifetime", c, n, v.started)
	}
	if c.ExpiresAt.Sub(c.IssuedAt) > MaxValidity {
		return grantTimeError("excess-lifetime", c, n, v.started)
	}
	if !n.Wall.Before(c.ExpiresAt) {
		return grantTimeError("expired", c, n, v.started)
	}
	// Convert signed wall-clock remaining validity to a local monotonic deadline,
	// then cap by the local challenge start. Network delay never buys fresh time.
	deadline := n.Monotonic + c.ExpiresAt.Sub(n.Wall)
	for _, cap := range []time.Duration{v.started + MaxValidity, v.absoluteMonotonic} {
		if cap < deadline {
			deadline = cap
		}
	}
	if n.Monotonic >= deadline {
		return fmt.Errorf("execution grant expired")
	}
	v.deadline = deadline
	v.generation = c.Generation
	v.sequence = c.Sequence
	v.challenge = ""
	return nil
}
func (v *Verifier) Remaining() time.Duration {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.revoked {
		return 0
	}
	d := v.deadline - v.clock().Monotonic
	if d < 0 {
		return 0
	}
	return d
}
func (v *Verifier) Revoke(generation uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.revoked = true
	if generation > v.generation {
		v.generation = generation
	}
}

func grantTimeError(reason string, c Claims, n ClockReading, started time.Duration) error {
	return fmt.Errorf("invalid grant times: reason=%s issuedAt=%s expiresAt=%s acceptanceWall=%s signedLifetimeNs=%d challengeElapsedNs=%d", reason, c.IssuedAt.UTC().Format(time.RFC3339Nano), c.ExpiresAt.UTC().Format(time.RFC3339Nano), n.Wall.UTC().Format(time.RFC3339Nano), c.ExpiresAt.Sub(c.IssuedAt).Nanoseconds(), (n.Monotonic - started).Nanoseconds())
}
