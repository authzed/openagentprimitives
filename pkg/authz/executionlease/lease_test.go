package executionlease

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

type testAuthority struct {
	generation, sequence uint64
	denied               bool
}

func (a *testAuthority) Advance(_ context.Context, _ RenewalRequest) (uint64, uint64, error) {
	if a.denied {
		return 0, 0, errors.New("revoked")
	}
	a.sequence++
	return a.generation, a.sequence, nil
}
func leaseFixture(t *testing.T) (*Issuer, *Verifier, *testAuthority, *time.Time) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: priv}, nil)
	require.NoError(t, err)
	now := time.Now()
	a := &testAuthority{generation: 1}
	scope := Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
	i := &Issuer{Signer: signer, Authority: a, Now: func() time.Time { return now }}
	v := NewVerifier(scope, pub, now.Add(time.Minute), func() time.Time { return now })
	return i, v, a, &now
}
func TestExecutionLeaseBound(t *testing.T) {
	i, v, _, now := leaseFixture(t)
	req, err := v.Challenge()
	require.NoError(t, err)
	grant, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	*now = now.Add(8 * time.Second)
	require.NoError(t, v.Accept(context.Background(), grant))
	require.LessOrEqual(t, v.Remaining(), time.Second)
	*now = now.Add(2 * time.Second)
	require.Zero(t, v.Remaining())
}
func TestRevocationWinsRenewal(t *testing.T) {
	i, v, a, _ := leaseFixture(t)
	req, err := v.Challenge()
	require.NoError(t, err)
	a.denied = true
	_, err = i.Renew(context.Background(), req)
	require.Error(t, err)
	i.Authority = nil
	_, err = i.Renew(context.Background(), req)
	require.Error(t, err)
}
func TestRenewalCannotReplay(t *testing.T) {
	i, v, _, _ := leaseFixture(t)
	req, err := v.Challenge()
	require.NoError(t, err)
	g, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, v.Accept(context.Background(), g))
	require.Error(t, v.Accept(context.Background(), g))
}
func TestWrongAudience(t *testing.T) {
	i, v, _, _ := leaseFixture(t)
	req, err := v.Challenge()
	require.NoError(t, err)
	req.Scope.InstallationID = "other"
	g, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.Error(t, v.Accept(context.Background(), g))
}
func TestLeaseRejectsExpiredChallengeAndFutureGrant(t *testing.T) {
	for _, delta := range []time.Duration{11 * time.Second, -time.Second} {
		t.Run(delta.String(), func(t *testing.T) {
			i, v, _, now := leaseFixture(t)
			req, err := v.Challenge()
			require.NoError(t, err)
			if delta < 0 {
				i.Now = func() time.Time { return now.Add(2 * time.Second) }
			}
			g, err := i.Renew(context.Background(), req)
			require.NoError(t, err)
			if delta > 0 {
				*now = now.Add(delta)
			}
			require.Error(t, v.Accept(context.Background(), g))
		})
	}
}

func TestVerifierRejectsChangedScopeCountersAndTrust(t *testing.T) {
	for _, change := range []string{"owner", "attempt", "policy", "generation", "sequence", "key", "expiry"} {
		t.Run(change, func(t *testing.T) {
			i, v, a, _ := leaseFixture(t)
			req, err := v.Challenge()
			require.NoError(t, err)
			g, err := i.Renew(context.Background(), req)
			require.NoError(t, err)
			require.NoError(t, v.Accept(context.Background(), g))
			req, err = v.Challenge()
			require.NoError(t, err)
			switch change {
			case "owner":
				req.Scope.OwnerUID = "other"
			case "attempt":
				req.Scope.AttemptID = "other"
			case "policy":
				req.Scope.PolicyDigest = "other"
			case "generation":
				a.generation = 0
			case "sequence":
				a.sequence = 0
			case "expiry":
				req.AbsoluteExpiry = req.AbsoluteExpiry.Add(time.Minute)
			case "key":
				_, priv, err := ed25519.GenerateKey(rand.Reader)
				require.NoError(t, err)
				i.Signer, err = jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: priv}, nil)
				require.NoError(t, err)
			}
			g, err = i.Renew(context.Background(), req)
			if change == "generation" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Error(t, v.Accept(context.Background(), g))
		})
	}
}
func TestClockRollbackCannotIncreaseDeadline(t *testing.T) {
	i, v, _, now := leaseFixture(t)
	req, err := v.Challenge()
	require.NoError(t, err)
	g, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, v.Accept(context.Background(), g))
	*now = now.Add(8 * time.Second)
	remaining := v.Remaining()
	*now = now.Add(-time.Hour)
	require.LessOrEqual(t, v.Remaining(), remaining)
}
func TestRevokedVerifierNeverAcceptsAgain(t *testing.T) {
	i, v, _, _ := leaseFixture(t)
	req, err := v.Challenge()
	require.NoError(t, err)
	g, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	v.Revoke(2)
	require.Error(t, v.Accept(context.Background(), g))
	require.Zero(t, v.Remaining())
	_, err = v.Challenge()
	require.Error(t, err)
}
func TestSlowAuthorityCheckCannotIssueFreshWindow(t *testing.T) {
	i, v, _, now := leaseFixture(t)
	i.Authority = advancingAuthority{advance: func() { *now = now.Add(11 * time.Second) }}
	req, err := v.Challenge()
	require.NoError(t, err)
	_, err = i.Renew(context.Background(), req)
	require.Error(t, err)
}

type advancingAuthority struct{ advance func() }

func (a advancingAuthority) Advance(context.Context, RenewalRequest) (uint64, uint64, error) {
	a.advance()
	return 1, 1, nil
}

func TestVerifierRejectsLowerSignedGeneration(t *testing.T) {
	i, v, a, _ := leaseFixture(t)
	a.generation = 2
	req, err := v.Challenge()
	require.NoError(t, err)
	g, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, v.Accept(context.Background(), g))
	a.generation = 1
	req, err = v.Challenge()
	require.NoError(t, err)
	g, err = i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.Error(t, v.Accept(context.Background(), g))
}

func TestAbsoluteExpiryPinnedAcrossIndependentWallRollback(t *testing.T) {
	i, old, _, now := leaseFixture(t)
	wall := now.Round(0)
	mono := time.Duration(0)
	absolute := wall.Add(5 * time.Second)
	v := NewVerifierWithClock(old.scope, old.key, absolute, func() ClockReading { return ClockReading{Wall: wall, Monotonic: mono} })
	i.Now = func() time.Time { return wall }
	req, err := v.Challenge()
	require.NoError(t, err)
	g, err := i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, v.Accept(context.Background(), g))
	mono = 3 * time.Second
	wall = wall.Add(time.Second) // elapsed +3s, wall only +1s: rollback by 2s.
	req, err = v.Challenge()
	require.NoError(t, err)
	g, err = i.Renew(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, v.Accept(context.Background(), g))
	require.LessOrEqual(t, v.Remaining(), 2*time.Second)
	mono = 5 * time.Second
	require.Zero(t, v.Remaining())
	_, err = v.Challenge()
	require.Error(t, err)
}

func TestMonotonicAbsoluteExpiryDoesNotRemapAfterRepeatedRollback(t *testing.T) {
	i, old, _, now := leaseFixture(t)
	wall := now.Round(0)
	mono := time.Duration(0)
	v := NewVerifierWithClock(old.scope, old.key, wall.Add(5*time.Second), func() ClockReading { return ClockReading{Wall: wall, Monotonic: mono} })
	i.Now = func() time.Time { return wall }
	for elapsed := time.Second; elapsed < 5*time.Second; elapsed += time.Second {
		mono = elapsed // wall deliberately remains fixed while elapsed time advances.
		req, err := v.Challenge()
		require.NoError(t, err)
		g, err := i.Renew(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, v.Accept(context.Background(), g))
		require.LessOrEqual(t, v.Remaining(), 5*time.Second-elapsed)
	}
	mono = 5 * time.Second
	require.Zero(t, v.Remaining())
	_, err := v.Challenge()
	require.Error(t, err)
}
