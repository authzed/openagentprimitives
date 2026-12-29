//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"errors"
	"testing"

	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
)

func TestRecoveryLoopsContainDespiteLedgerFailure(t *testing.T) {
	for _, loop := range []string{"recovery-only", "pending"} {
		for _, known := range []bool{false, true} {
			name := "late"
			if known {
				name = "known"
			}
			t.Run(loop+"/"+name, func(t *testing.T) {
				id := processID{PID: 100003, Version: 7}
				r := domainRecord{Version: 1, Ownership: desktopvm.Ownership{Handle: "test", Token: "token", Directory: "/private/unused"}, BootDispatched: true}
				if known {
					r.Physical = &id
				}
				failure := errors.New("injected ledger fsync failure")
				stopped := errors.New("test stopped still-uncertain recovery")
				signals, terminations, pauses, discoveries := 0, 0, 0, 0
				ops := recoveryOps{
					fence: func(got domainRecord) (domainRecord, error) {
						require.Positive(t, signals, "physical signal must precede failed persistence")
						require.Equal(t, &id, got.Physical)
						return domainRecord{}, failure
					},
					discover: func(context.Context, desktopvm.Ownership) ([]processID, error) {
						discoveries++
						if discoveries == 1 {
							return []processID{id}, nil
						}
						return nil, nil
					},
					signal: func(_ context.Context, _ desktopvm.Ownership, got processID) error {
						require.Equal(t, id, got)
						signals++
						return nil
					},
					terminate: func(_ context.Context, got domainRecord) error {
						terminations++
						require.Equal(t, &id, got.Physical)
						require.False(t, got.Fenced)
						// Even a later successful proof must not erase this iteration's
						// failed transaction or stop its independent recovery loop.
						if known {
							return nil
						}
						return failure
					},
					pause: func() error {
						pauses++
						if pauses == 2 {
							return stopped
						}
						return nil
					},
				}
				var err error
				if loop == "recovery-only" {
					err = recoverOwned(r, ops)
				} else {
					w := &nativeWorker{record: r}
					err = w.reapPendingUsing(ops)
				}
				require.ErrorIs(t, err, stopped)
				require.GreaterOrEqual(t, signals, 2, "independent signaling must continue on every failed persistence iteration")
				require.Equal(t, 2, terminations, "ledger errors must not bypass physical termination attempts")
			})
		}
	}
}
