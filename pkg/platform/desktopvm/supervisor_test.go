package desktopvm

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

// The subprocess is the trusted supervisor; its fake physical VM stays live
// independently of the simulated helper. Only physical Kill followed by Wait
// permits the "terminated" output. No host VM/process enumeration is performed.
func TestSupervisorSubprocess(t *testing.T) {
	if mode := os.Getenv("OAP_SUPERVISOR_TEST_MODE"); mode != "" {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		c := &fakeClock{ticks: make(chan time.Time, 1)}
		lost := make(chan struct{})
		w := &fakeWorker{killed: make(chan struct{})}
		spec := WorkerSpec{Parent: os.Stdin, WorkerLost: lost, PublicKey: pub, Scope: executionlease.Scope{InstallationID: "test", OwnerUID: "o", ToolCallUID: "t", AttemptID: "a", PolicyDigest: "p"}, AbsoluteExpiry: c.Now().Wall.Add(time.Minute), Limits: Limits{CPUs: 1, MemoryBytes: 1024, DiskBytes: 1024, MaxDuration: time.Minute}}
		s, err := NewSupervisor(spec, w, c)
		if err != nil {
			panic(err)
		}
		req, err := s.Challenge()
		if err != nil {
			panic(err)
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
		if err != nil {
			panic(err)
		}
		data, err := json.Marshal(executionlease.Claims{RenewalRequest: req, Generation: 1, Sequence: 1, IssuedAt: c.Now().Wall, ExpiresAt: c.Now().Wall.Add(10 * time.Second)})
		if err != nil {
			panic(err)
		}
		signed, err := signer.Sign(data)
		if err != nil {
			panic(err)
		}
		token, err := signed.CompactSerialize()
		if err != nil {
			panic(err)
		}
		if err := s.Accept(context.Background(), executionlease.Grant{Signed: token}); err != nil {
			panic(err)
		}
		if err := s.Start(context.Background(), Resources{CPUs: 1, MemoryBytes: 1024, DiskBytes: 1024}); err != nil {
			panic(err)
		}
		fmt.Println("ready")
		switch mode {
		case "helper":
			close(lost)
		case "lease":
			c.advance(10 * time.Second)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.Await(ctx); err != nil {
			panic(err)
		}
		if w.alive() || s.Snapshot().TerminatedAt.IsZero() {
			panic("unconfirmed physical stop")
		}
		fmt.Println("terminated")
		return
	}
	for _, mode := range []string{"parent", "helper", "lease"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSupervisorSubprocess$")
			cmd.Env = append(os.Environ(), "OAP_SUPERVISOR_TEST_MODE="+mode)
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Start())
			scan := bufio.NewScanner(stdout)
			require.True(t, scan.Scan(), stderr.String())
			require.Equal(t, "ready", scan.Text())
			if mode == "parent" {
				require.NoError(t, stdin.Close())
			}
			require.True(t, scan.Scan(), stderr.String())
			require.Equal(t, "terminated", scan.Text())
			require.NoError(t, cmd.Wait(), stderr.String())
		})
	}
}

func TestRestartRejectsPartialJournalAndDoesNotTouchUnrelatedFiles(t *testing.T) {
	b, _, _, r, key, cfg := setup(t)
	authorize(t, b, r, key, 1)
	require.NoError(t, b.Close())
	require.NoError(t, os.WriteFile(cfg.Directory+"/pending-interrupted", []byte("{"), 0600))
	_, err := NewBroker(cfg)
	require.Error(t, err)
	data, err := os.ReadFile(cfg.Directory + "/pending-interrupted")
	require.NoError(t, err)
	require.Equal(t, "{", string(data))
	require.NoError(t, os.Remove(cfg.Directory+"/pending-interrupted"))
	require.NoError(t, os.MkdirAll(cfg.Directory+"-guests/unrelated", 0700))
	_, err = NewBroker(cfg)
	require.Error(t, err)
	_, err = os.Stat(cfg.Directory + "-guests/unrelated")
	require.NoError(t, err)
}
func TestJournalExclusiveLockAndScopeFreeze(t *testing.T) {
	b, _, _, r, _, cfg := setup(t)
	_, err := NewBroker(cfg)
	require.Error(t, err)
	_, err = b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	for _, change := range []func(*executionlease.Scope){func(s *executionlease.Scope) { s.InstallationID = "other" }, func(s *executionlease.Scope) { s.OwnerUID = "other" }, func(s *executionlease.Scope) { s.PolicyDigest = "other" }} {
		s := r.Scope
		change(&s)
		_, err = b.Recover(context.Background(), s)
		require.Error(t, err)
	}
}

func TestRecoveryRejectsChangedOwnedDirectory(t *testing.T) {
	b, p, _, r, _, cfg := setup(t)
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	require.NoError(t, b.Close())
	p.recovered = nil
	path := cfg.Directory + "/" + string(h) + ".json"
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var record Record
	require.NoError(t, json.Unmarshal(data, &record))
	record.Ownership.Directory = t.TempDir()
	data, err = json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	_, err = NewBroker(cfg)
	require.Error(t, err)
	require.Empty(t, p.recovered, "invalid ownership must never reach process reaper")
}

func TestClosedBrokerCannotOverwriteRecoveredJournal(t *testing.T) {
	b, _, _, r, _, cfg := setup(t)
	h, err := b.Recover(context.Background(), r.Scope)
	require.NoError(t, err)
	require.NoError(t, b.Close())
	next, err := NewBroker(cfg)
	require.NoError(t, err)
	defer next.Close()
	require.Error(t, b.Revoke(context.Background(), h, RevocationRequest{OwnerUID: "owner", AttemptID: "attempt", Generation: 99}))
	data, err := os.ReadFile(cfg.Directory + "/" + string(h) + ".json")
	require.NoError(t, err)
	var record Record
	require.NoError(t, json.Unmarshal(data, &record))
	require.NotEqual(t, uint64(99), record.State.Generation)
}

// AuthorizationDeadline is a shared-clock coordinate, never a fresh duration
// for a receiving process. An RPC delayed past this value must be rejected.
func TestUnarmedSupervisorHasNoTransferableDeadline(t *testing.T) {
	if got := (&Supervisor{}).AuthorizationDeadline(); got != 0 {
		t.Fatalf("unarmed deadline %v", got)
	}
}

// A bare supervisor deliberately avoids expiry polling/background clock writers.
func TestSupervisorPowerEntryObservationHasNoAuthoritySideEffects(t *testing.T) {
	c := &fakeClock{ticks: make(chan time.Time, 1)}
	v := executionlease.NewVerifierWithClock(executionlease.Scope{}, nil, c.Now().Wall.Add(time.Minute), c.Now)
	s := &Supervisor{verifier: v, clock: c, state: State{Phase: Ready}, armed: true}
	before := s.state
	c.advance(20 * time.Second)
	got := s.ObservePowerEntry()
	require.Equal(t, before, got.State)
	require.False(t, got.AuthorityValid)
	require.Equal(t, 20*time.Second, got.At.Monotonic)
	require.Equal(t, before, s.state, "observation must not trigger expiry stop")
	// No high-water advance: a backward sample remains at the original floor.
	c.mu.Lock()
	c.n = time.Second
	c.mu.Unlock()
	require.Equal(t, time.Second, v.ObserveAuthority().At.Monotonic)
	s.armed = false
	require.False(t, s.ObservePowerEntry().AuthorityValid)
}

func TestSupervisorPowerEntryObservationSerializesWithAccept(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	wall := time.Unix(1700000000, 0)
	scope := executionlease.Scope{InstallationID: "test", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
	entered, release := make(chan struct{}), make(chan struct{})
	var gate atomic.Bool
	var s *Supervisor
	v := executionlease.NewVerifierWithClock(scope, pub, wall.Add(time.Minute), func() executionlease.ClockReading {
		if gate.CompareAndSwap(true, false) {
			if s.mu.TryLock() {
				s.mu.Unlock()
				t.Error("supervisor lock absent at observation clock point")
			}
			close(entered)
			<-release
		}
		return executionlease.ClockReading{Wall: wall, Monotonic: time.Second}
	})
	req, err := v.Challenge()
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, err)
	data, err := json.Marshal(executionlease.Claims{RenewalRequest: req, Generation: 1, Sequence: 1, IssuedAt: wall, ExpiresAt: wall.Add(10 * time.Second)})
	require.NoError(t, err)
	signed, err := signer.Sign(data)
	require.NoError(t, err)
	token, err := signed.CompactSerialize()
	require.NoError(t, err)
	s = &Supervisor{verifier: v, state: State{Phase: Reserved}}
	gate.Store(true)
	observed := make(chan PowerEntryObservation, 1)
	go func() { observed <- s.ObservePowerEntry() }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("observation did not reach clock")
	}
	accepted := make(chan error, 1)
	go func() { accepted <- s.Accept(context.Background(), executionlease.Grant{Signed: token}) }()
	close(release)
	got := <-observed
	require.NoError(t, <-accepted)
	require.False(t, got.AuthorityValid, "later first grant cannot alter unarmed historical witness")
	require.Equal(t, Reserved, got.State.Phase)
	require.True(t, s.ObservePowerEntry().AuthorityValid)
}
