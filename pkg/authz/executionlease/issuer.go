package executionlease

import (
	"context"
	"encoding/json"
	"fmt"
	jose "github.com/go-jose/go-jose/v4"
	"time"
)

// issuerClockBudget shifts the validity window earlier to accommodate bounded
// control/host clock skew without relaxing the verifier's future-time rejection.
const issuerClockBudget = time.Second

type Issuer struct {
	Signer    jose.Signer
	Authority Authority
	Now       func() time.Time
}

func (i *Issuer) Renew(ctx context.Context, r RenewalRequest) (Grant, error) {
	if i == nil || i.Signer == nil || i.Authority == nil {
		return Grant{}, fmt.Errorf("execution issuer is not configured")
	}
	if err := r.Scope.Validate(); err != nil {
		return Grant{}, err
	}
	if r.Nonce == "" || r.AbsoluteExpiry.IsZero() {
		return Grant{}, fmt.Errorf("missing challenge or expiry")
	}
	now := time.Now
	if i.Now != nil {
		now = i.Now
	}
	started := now()
	expiry := started.Add(MaxValidity)
	if r.AbsoluteExpiry.Before(expiry) {
		expiry = r.AbsoluteExpiry
	}
	// Clip first, then shorten even an absolute-expiry-limited window. Checks use
	// actual time; IssuedAt is the conservative window start, not the time of
	// the fresh authority decision. Neither expiry nor freshness is extended.
	expiry = expiry.Add(-issuerClockBudget)
	if !started.Before(expiry) {
		return Grant{}, fmt.Errorf("execution expired")
	}
	generation, sequence, err := i.Authority.Advance(ctx, r)
	if err != nil {
		return Grant{}, err
	}
	if err := ctx.Err(); err != nil {
		return Grant{}, err
	}
	if generation == 0 || sequence == 0 || !now().Before(expiry) {
		return Grant{}, fmt.Errorf("authority check expired or returned invalid counters")
	}
	data, err := json.Marshal(Claims{RenewalRequest: r, Generation: generation, Sequence: sequence, IssuedAt: started.Add(-issuerClockBudget), ExpiresAt: expiry})
	if err != nil {
		return Grant{}, err
	}
	signed, err := i.Signer.Sign(data)
	if err != nil {
		return Grant{}, err
	}
	compact, err := signed.CompactSerialize()
	return Grant{Signed: compact}, err
}
