package executionlease

import (
	"context"
	"encoding/json"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

// Exercise the production signed wire representation, not reconstructed claims.
func windowWire(t *testing.T, i *Issuer, v *Verifier) (Grant, Claims) {
	t.Helper()
	request, err := v.Challenge()
	require.NoError(t, err)
	data, err := json.Marshal(request)
	require.NoError(t, err)
	var r RenewalRequest
	require.NoError(t, json.Unmarshal(data, &r))
	g, err := i.Renew(context.Background(), r)
	require.NoError(t, err)
	data, err = json.Marshal(g)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &g))
	signed, err := jose.ParseSigned(g.Signed, []jose.SignatureAlgorithm{jose.EdDSA})
	require.NoError(t, err)
	data, err = signed.Verify(v.key)
	require.NoError(t, err)
	var c Claims
	require.NoError(t, json.Unmarshal(data, &c))
	return g, c
}

func TestIssuerWindowCrossClockWire(t *testing.T) {
	for _, offset := range []time.Duration{-time.Second, 0, 41383752 * time.Nanosecond, time.Second} {
		for _, cost := range []time.Duration{0, 2 * time.Second} {
			t.Run(offset.String()+"/"+cost.String(), func(t *testing.T) {
				i, old, a, n := leaseFixture(t)
				base := n.Round(0)
				wall := base
				mono := time.Duration(0)
				issuerNow := base.Add(offset)
				v := NewVerifierWithClock(old.scope, old.key, base.Add(time.Minute), func() ClockReading { return ClockReading{wall, mono} })
				i.Now = func() time.Time { return issuerNow }
				i.Authority = advancingAuthority{func() {
					require.True(t, issuerNow.Equal(base.Add(offset)))
					a.sequence++
					issuerNow = issuerNow.Add(cost)
					wall = wall.Add(cost)
					mono += cost
				}}
				g, c := windowWire(t, i, v)
				require.NoError(t, v.Accept(context.Background(), g))
				require.True(t, c.IssuedAt.Equal(base.Add(offset-time.Second)))
				require.True(t, c.ExpiresAt.Equal(base.Add(offset+9*time.Second)))
				require.Equal(t, MaxValidity, c.ExpiresAt.Sub(c.IssuedAt))
				require.Equal(t, 9*time.Second+offset-cost, v.Remaining())
				require.Equal(t, uint64(1), a.sequence)
			})
		}
	}
}

func TestIssuerWindowAbsoluteAndFreshCheck(t *testing.T) {
	for _, tc := range []struct {
		name           string
		absolute, cost time.Duration
		cancel         bool
		calls          int
		wantErr        bool
	}{
		{"at budget", time.Second, 0, false, 0, true},
		{"below budget", 500 * time.Millisecond, 0, false, 0, true},
		{"clipped valid", 3 * time.Second, time.Second, false, 1, false},
		{"clipped consumed", 3 * time.Second, 2 * time.Second, false, 1, true},
		{"slow check", time.Minute, 9 * time.Second, false, 1, true},
		{"canceled", time.Minute, 0, true, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, v, _, now := leaseFixture(t)
			start := *now
			calls := 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			i.Authority = advancingAuthority{func() {
				calls++
				*now = now.Add(tc.cost)
				if tc.cancel {
					cancel()
				}
			}}
			r, err := v.Challenge()
			require.NoError(t, err)
			r.AbsoluteExpiry = start.Add(tc.absolute)
			g, err := i.Renew(ctx, r)
			require.Equal(t, tc.calls, calls)
			if tc.wantErr {
				require.Error(t, err)
				require.Empty(t, g.Signed)
				return
			}
			require.NoError(t, err)
			s, err := jose.ParseSigned(g.Signed, []jose.SignatureAlgorithm{jose.EdDSA})
			require.NoError(t, err)
			b, err := s.Verify(v.key)
			require.NoError(t, err)
			var c Claims
			require.NoError(t, json.Unmarshal(b, &c))
			require.True(t, c.ExpiresAt.Equal(r.AbsoluteExpiry.Add(-time.Second)))
			require.True(t, c.AbsoluteExpiry.Equal(r.AbsoluteExpiry))
		})
	}
}

func TestIssuerWindowDelayedAheadClockCaps(t *testing.T) {
	for _, tc := range []struct {
		name            string
		absolute, delay time.Duration
		expired         bool
	}{
		{"challenge cap", time.Minute, 2 * time.Second, false},
		{"absolute cap", 5 * time.Second, 2 * time.Second, false},
		{"challenge expired", time.Minute, 10 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, old, _, n := leaseFixture(t)
			base := n.Round(0)
			wall := base
			mono := time.Duration(0)
			v := NewVerifierWithClock(old.scope, old.key, base.Add(tc.absolute), func() ClockReading { return ClockReading{wall, mono} })
			i.Now = func() time.Time { return base.Add(3 * time.Second) }
			g, _ := windowWire(t, i, v)
			wall = base.Add(tc.delay)
			mono = tc.delay
			err := v.Accept(context.Background(), g)
			if tc.expired {
				require.Error(t, err)
				require.Zero(t, v.Remaining())
				return
			}
			require.NoError(t, err)
			cap := MaxValidity
			if tc.absolute < cap {
				cap = tc.absolute
			}
			require.LessOrEqual(t, v.Remaining(), cap-tc.delay)
			wall = wall.Add(-time.Hour)
			mono = cap
			require.Zero(t, v.Remaining())
		})
	}
}

func TestIssuerWindowRenewalAndRollback(t *testing.T) {
	i, old, a, n := leaseFixture(t)
	base := n.Round(0)
	wall := base
	mono := time.Duration(0)
	v := NewVerifierWithClock(old.scope, old.key, base.Add(20*time.Second), func() ClockReading { return ClockReading{wall, mono} })
	i.Now = func() time.Time { return wall.Add(-time.Second) }
	for step := 0; step < 5; step++ {
		g, _ := windowWire(t, i, v)
		require.NoError(t, v.Accept(context.Background(), g))
		require.Equal(t, 8*time.Second, v.Remaining())
		mono += RenewalInterval
		wall = wall.Add(RenewalInterval)
		require.Equal(t, 6*time.Second, v.Remaining())
	}
	require.Equal(t, uint64(5), a.sequence)
	// Rollback during authority work cannot reset the window or host challenge cap.
	i.Authority = advancingAuthority{func() { wall = wall.Add(-time.Hour); mono += MaxValidity }}
	g, _ := windowWire(t, i, v)
	require.Error(t, v.Accept(context.Background(), g))
	require.Zero(t, v.Remaining())
}
