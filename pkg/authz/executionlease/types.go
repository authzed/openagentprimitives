// Package executionlease defines trusted control-plane execution authority.
// Neither renewal requests nor grants are guest APIs. Only the host supervisor
// holds the verifier; only the operator holds the signing key and authority store.
package executionlease

import (
	"context"
	"fmt"
	"time"
)

const RenewalInterval = 2 * time.Second
const MaxValidity = 10 * time.Second

type Scope struct {
	InstallationID string `json:"installationID"`
	OwnerUID       string `json:"ownerUID"`
	ToolCallUID    string `json:"toolCallUID"`
	AttemptID      string `json:"attemptID"`
	PolicyDigest   string `json:"policyDigest"`
}

func (s Scope) Validate() error {
	if s.InstallationID == "" || s.OwnerUID == "" || s.ToolCallUID == "" || s.AttemptID == "" || s.PolicyDigest == "" {
		return fmt.Errorf("incomplete execution scope")
	}
	return nil
}

type RenewalRequest struct {
	Scope          Scope     `json:"scope"`
	Nonce          string    `json:"nonce"`
	AbsoluteExpiry time.Time `json:"absoluteExpiry"`
}
type Claims struct {
	RenewalRequest
	Generation uint64    `json:"generation"`
	Sequence   uint64    `json:"sequence"`
	IssuedAt   time.Time `json:"issuedAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}
type Grant struct {
	Signed string `json:"signed"`
}

// Authority checks fresh external standing and serializes renewal with durable
// revocation using optimistic concurrency. Conflicts deny, never retry blindly.
type Authority interface {
	Advance(context.Context, RenewalRequest) (uint64, uint64, error)
}
