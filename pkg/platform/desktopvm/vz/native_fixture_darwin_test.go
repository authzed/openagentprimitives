//go:build darwin && arm64 && cgo

package vz

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

func TestNativeFixtureCurrentImageResources(t *testing.T) {
	for _, mode := range []string{"", "lease", "absolute", "helper", "supervisor", "parent", "preack-helper", "wedged", "guest", "execution"} {
		t.Run(mode, func(t *testing.T) {
			resources, err := nativeContainmentResources(mode)
			require.NoError(t, err)
			require.Equal(t, desktopvm.Resources{CPUs: 2, MemoryBytes: 3 << 30, DiskBytes: 12 << 30}, resources)
		})
	}
}

func TestNativeFixtureUnknownModeRejected(t *testing.T) {
	for _, mode := range []string{"leases", "revoke", "HELPER", " parent"} {
		t.Run(mode, func(t *testing.T) {
			_, err := nativeContainmentResources(mode)
			require.Error(t, err)
		})
	}
}

func TestNativeFixtureLiveIdentityRejectsDeadOrReusedProcess(t *testing.T) {
	want := processID{PID: 123, Version: 4, Unique: 5, StartSeconds: 6, StartMicros: 7, Executable: physicalExecutable, Boot: "test-boot"}
	reused := want
	reused.Version++
	for _, tc := range []struct {
		name    string
		got     processID
		err     error
		wantErr bool
	}{
		{name: "same birth is alive", got: want},
		{name: "physical already absent", err: syscall.ESRCH, wantErr: true},
		{name: "PID reused", got: reused, wantErr: true},
		{name: "identity unavailable", err: syscall.EPERM, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := nativeContainmentLiveIdentity(want, func(int) (processID, error) { return tc.got, tc.err })
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNativeFixturePreActionRejectsPriorShutdown(t *testing.T) {
	for _, state := range []desktopvm.State{
		{Phase: desktopvm.Terminated, Revoked: true, TerminatedAt: time.Now()},
		{Phase: desktopvm.Ready, Revoked: true, Error: "host I/O ceiling exceeded"},
		{Phase: desktopvm.Failed, ObservationFailed: true},
		{Phase: desktopvm.Ready, TerminatedAt: time.Now()},
		{Phase: desktopvm.Starting},
	} {
		require.Error(t, nativeContainmentReady(state))
	}
	require.NoError(t, nativeContainmentReady(desktopvm.State{Phase: desktopvm.Ready}))
}

func TestNativeFixtureBlockedOutputLeavesPendingPayload(t *testing.T) {
	read, write := io.Pipe()
	defer read.Close()
	defer write.Close()
	reserved := make(chan int64, 1)
	reserved <- 21
	done := make(chan error, 1)
	wrote := make(chan error, 1)
	go func() {
		_, err := write.Write([]byte("native-wedged-output\n"))
		wrote <- err
		done <- err
	}()
	var consumed bytes.Buffer
	require.NoError(t, nativeContainmentBlockOutput(context.Background(), io.TeeReader(read, &consumed), reserved, done))
	require.Equal(t, "n", consumed.String())
	select {
	case <-done:
		t.Fatal("output completed despite unread first-frame bytes")
	default:
	}
	require.NoError(t, read.Close())
	require.Error(t, <-wrote)
}

func TestNativeFixtureBlockedOutputRejectsUnprovedOrCompletedStream(t *testing.T) {
	for _, n := range []int64{0, 1, 22, 1<<20 + 1} {
		reserved := make(chan int64, 1)
		reserved <- n
		require.Error(t, nativeContainmentBlockOutput(context.Background(), strings.NewReader("x"), reserved, make(chan error, 1)))
	}
	reserved := make(chan int64, 1)
	reserved <- 21
	done := make(chan error, 1)
	done <- errors.New("native-output transport failed")
	require.ErrorContains(t, nativeContainmentBlockOutput(context.Background(), strings.NewReader("x"), reserved, done), "native-output transport failed")
	reserved <- 21
	done <- nil
	require.Error(t, nativeContainmentBlockOutput(context.Background(), strings.NewReader("x"), reserved, done))
	reserved <- 21
	require.Error(t, nativeContainmentBlockOutput(context.Background(), strings.NewReader(""), reserved, make(chan error, 1)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, nativeContainmentBlockOutput(ctx, strings.NewReader("x"), make(chan int64), make(chan error, 1)))
}

func TestNativeFixtureAbsoluteLifetimePreservesWholeInvocationBudget(t *testing.T) {
	created := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	absolute, maxDuration := nativeContainmentLifetime("absolute", created)
	require.Equal(t, created.Add(90*time.Second), absolute)
	require.Equal(t, 2*time.Minute, maxDuration)
}

func TestNativeFixtureAbsoluteObservationWindow(t *testing.T) {
	created := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	absolute := created.Add(90 * time.Second)
	for _, tc := range []struct{ elapsed, wait time.Duration }{
		{22 * time.Second, 58 * time.Second},
		{80 * time.Second, 0},
		{84 * time.Second, 0},
	} {
		wait, until, err := nativeContainmentAbsoluteWindow(absolute, created.Add(tc.elapsed))
		require.NoError(t, err)
		require.Equal(t, tc.wait, wait)
		require.Equal(t, created.Add(95*time.Second), until)
	}
	_, _, err := nativeContainmentAbsoluteWindow(absolute, absolute)
	require.Error(t, err)
}

func TestNativeFixtureRenewalClipsOriginalAbsolute(t *testing.T) {
	created := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	absolute := created.Add(90 * time.Second)
	for _, tc := range []struct{ issued, expiry time.Duration }{
		{0, 10 * time.Second},
		{80 * time.Second, 90 * time.Second},
		{85 * time.Second, 90 * time.Second},
		{89 * time.Second, 90 * time.Second},
	} {
		expiry, err := nativeContainmentClaimExpiry(created.Add(tc.issued), absolute)
		require.NoError(t, err)
		require.Equal(t, created.Add(tc.expiry), expiry)
		require.LessOrEqual(t, expiry.Sub(created.Add(tc.issued)), executionlease.MaxValidity)
	}
	_, err := nativeContainmentClaimExpiry(absolute, absolute)
	require.Error(t, err)
}

func TestNativeFixtureCleanupRetriesOnlyConfirmedOwnedLock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts, probes, waits := 0, 0, 0
	err := nativeContainmentRetryCleanup(ctx, func() error {
		attempts++
		if attempts == 1 {
			return syscall.EWOULDBLOCK
		}
		return nil
	}, func() (bool, error) { probes++; return true, nil }, func(got context.Context, delay time.Duration) error {
		require.Same(t, ctx, got)
		require.Equal(t, 25*time.Millisecond, delay)
		waits++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Equal(t, 1, probes)
	require.Equal(t, 1, waits)
}

func TestNativeFixtureCleanupPreservesUnclassifiedErrors(t *testing.T) {
	uncertain := errors.New("owned lock probe uncertain")
	for _, tc := range []struct {
		name         string
		operationErr error
		busy         bool
		probeErr     error
		wantProbe    bool
	}{
		{"wrapped I/O EAGAIN", &os.PathError{Op: "read", Path: "domain.json", Err: syscall.EAGAIN}, true, nil, false},
		{"identity error", syscall.EPERM, true, nil, false},
		{"unknown launch", errors.New("unacknowledged launch"), true, nil, false},
		{"lock not contended", syscall.EWOULDBLOCK, false, nil, true},
		{"lock uncertain", syscall.EWOULDBLOCK, true, uncertain, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, probes := 0, 0
			err := nativeContainmentRetryCleanup(context.Background(), func() error { attempts++; return tc.operationErr }, func() (bool, error) { probes++; return tc.busy, tc.probeErr }, func(context.Context, time.Duration) error { t.Fatal("unclassified error retried"); return nil })
			require.ErrorIs(t, err, tc.operationErr)
			if tc.probeErr != nil {
				require.ErrorIs(t, err, tc.probeErr)
			}
			require.Equal(t, 1, attempts)
			if tc.wantProbe {
				require.Equal(t, 1, probes)
			} else {
				require.Zero(t, probes)
			}
		})
	}
}

func TestNativeFixtureCleanupRetryKeepsOriginalContextBound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	err := nativeContainmentRetryCleanup(ctx, func() error { attempts++; return syscall.EWOULDBLOCK }, func() (bool, error) { return true, nil }, func(got context.Context, _ time.Duration) error {
		require.Same(t, ctx, got)
		cancel()
		return got.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, syscall.EWOULDBLOCK)
	require.Equal(t, 1, attempts)
}

func TestNativeFixtureRenewalAcceptedContinuouslyThroughAbsoluteWindow(t *testing.T) {
	created := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	absolute := created.Add(90 * time.Second)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, err)
	scope := executionlease.Scope{InstallationID: "test", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
	elapsed := time.Duration(0)
	verifier := executionlease.NewVerifierWithClock(scope, pub, absolute, func() executionlease.ClockReading {
		return executionlease.ClockReading{Wall: created.Add(elapsed), Monotonic: elapsed}
	})
	boundedRenewals := 0
	for elapsed = 0; elapsed < 90*time.Second; elapsed += 2 * time.Second {
		req, err := verifier.Challenge()
		require.NoError(t, err)
		now := created.Add(elapsed)
		expires, err := nativeContainmentClaimExpiry(now, absolute)
		require.NoError(t, err)
		require.False(t, expires.After(absolute))
		body, err := json.Marshal(executionlease.Claims{RenewalRequest: req, Generation: 1, Sequence: uint64(elapsed/time.Second) + 1, IssuedAt: now, ExpiresAt: expires})
		require.NoError(t, err)
		signed, err := signer.Sign(body)
		require.NoError(t, err)
		token, err := signed.CompactSerialize()
		require.NoError(t, err)
		require.NoError(t, verifier.Accept(context.Background(), executionlease.Grant{Signed: token}))
		require.Greater(t, verifier.Remaining(), time.Duration(0))
		require.LessOrEqual(t, verifier.Remaining(), 10*time.Second)
		if elapsed >= 80*time.Second {
			require.Equal(t, absolute, expires)
			boundedRenewals++
		}
	}
	require.Equal(t, 5, boundedRenewals)
	require.Zero(t, verifier.Remaining())
	_, err = verifier.Challenge()
	require.Error(t, err)
}

func TestNativeFixtureCleanupRetryCancellationCannotBecomeSuccess(t *testing.T) {
	for _, operationSucceeds := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		attempts := 0
		err := nativeContainmentRetryCleanup(ctx, func() error {
			attempts++
			if operationSucceeds {
				cancel()
				return nil
			}
			return syscall.EWOULDBLOCK
		}, func() (bool, error) { return true, nil }, func(context.Context, time.Duration) error { cancel(); return nil })
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		if !operationSucceeds {
			require.ErrorIs(t, err, syscall.EWOULDBLOCK)
		}
		require.Equal(t, 1, attempts)
	}
}
