package executionlease

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

func TestGrantTimeDiagnosticsAcrossIssuerWireAndHostClocks(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		offset       time.Duration
		mutate       func(*Claims)
	}{
		{name: "future issuer", reason: "future-issued", offset: time.Second + 250*time.Millisecond},
		{name: "expired issuer", reason: "expired", offset: -11 * time.Second},
		{name: "nonpositive signed interval", reason: "nonpositive-lifetime", mutate: func(c *Claims) { c.ExpiresAt = c.IssuedAt }},
		{name: "overlong signed interval", reason: "excess-lifetime", mutate: func(c *Claims) { c.ExpiresAt = c.IssuedAt.Add(MaxValidity + time.Nanosecond) }},
		{name: "valid nanosecond offset representation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer, old, _, _ := leaseFixture(t)
			base := time.Date(2026, 10, 31, 1, 22, 17, 123456789, time.UTC)
			hostWall, mono := base, time.Second
			issuer.Now = func() time.Time { return base.Add(tc.offset).In(time.FixedZone("issuer-zone", -4*60*60)) }
			verifier := NewVerifierWithClock(old.scope, old.key, base.Add(time.Minute), func() ClockReading { return ClockReading{Wall: hostWall, Monotonic: mono} })
			request, err := verifier.Challenge()
			require.NoError(t, err)
			requestJSON, err := json.Marshal(request)
			require.NoError(t, err)
			var wireRequest RenewalRequest
			require.NoError(t, json.Unmarshal(requestJSON, &wireRequest))
			grant, err := issuer.Renew(context.Background(), wireRequest)
			require.NoError(t, err)
			signed, err := jose.ParseSigned(grant.Signed, []jose.SignatureAlgorithm{jose.EdDSA})
			require.NoError(t, err)
			payload, err := signed.Verify(old.key)
			require.NoError(t, err)
			var claims Claims
			require.NoError(t, json.Unmarshal(payload, &claims))
			require.True(t, claims.IssuedAt.Equal(base.Add(tc.offset-issuerClockBudget)), "wire must preserve nanoseconds/timezone instant")
			require.Equal(t, MaxValidity, claims.ExpiresAt.Sub(claims.IssuedAt))
			// The real issuer cannot emit malformed intervals. Re-sign only those two
			// deliberate malformed claims with the fixture's authorized test key.
			if tc.mutate != nil {
				tc.mutate(&claims)
				payload, err = json.Marshal(claims)
				require.NoError(t, err)
				changed, err := issuer.Signer.Sign(payload)
				require.NoError(t, err)
				grant.Signed, err = changed.CompactSerialize()
				require.NoError(t, err)
			}
			wireJSON, err := json.Marshal(grant)
			require.NoError(t, err)
			var wireGrant Grant
			require.NoError(t, json.Unmarshal(wireJSON, &wireGrant))
			hostWall = hostWall.Add(20 * time.Millisecond)
			mono += 20 * time.Millisecond
			err = verifier.Accept(context.Background(), wireGrant)
			if tc.reason == "" {
				require.NoError(t, err)
				require.Equal(t, MaxValidity-issuerClockBudget-20*time.Millisecond, verifier.Remaining())
				return
			}
			require.ErrorContains(t, err, "invalid grant times: reason="+tc.reason)
			for _, field := range []string{"issuedAt=", "expiresAt=", "acceptanceWall=", "signedLifetimeNs=", "challengeElapsedNs=20000000"} {
				require.Contains(t, err.Error(), field)
			}
			require.Contains(t, err.Error(), hostWall.UTC().Format(time.RFC3339Nano))
			require.NotContains(t, err.Error(), "-04:00")
			require.Less(t, len(err.Error()), 512)
			require.NotContains(t, err.Error(), wireGrant.Signed)
			require.NotContains(t, err.Error(), request.Nonce)
			require.Zero(t, verifier.Remaining())
		})
	}
}

func TestUnverifiedOrWrongScopeGrantExposesNoTimeDiagnostics(t *testing.T) {
	for _, mode := range []string{"signature", "scope"} {
		t.Run(mode, func(t *testing.T) {
			issuer, verifier, _, now := leaseFixture(t)
			request, err := verifier.Challenge()
			require.NoError(t, err)
			if mode == "scope" {
				request.Scope.ToolCallUID = "different"
			}
			issuer.Now = func() time.Time { return now.Add(time.Second) }
			grant, err := issuer.Renew(context.Background(), request)
			require.NoError(t, err)
			if mode == "signature" {
				parts := strings.Split(grant.Signed, ".")
				parts[2] = "AAAA"
				grant.Signed = strings.Join(parts, ".")
			}
			err = verifier.Accept(context.Background(), grant)
			require.Error(t, err)
			for _, field := range []string{"issuedAt=", "expiresAt=", "acceptanceWall=", "signedLifetimeNs=", "challengeElapsedNs="} {
				require.NotContains(t, err.Error(), field)
			}
		})
	}
}
