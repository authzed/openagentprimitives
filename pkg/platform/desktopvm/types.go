// Package desktopvm owns disposable invocation VM admission and containment.
// No provider is registered by default: the production command fails closed.
package desktopvm

import (
	"context"
	"crypto/ed25519"
	"io"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
)

type Handle string
type Resources struct {
	CPUs                   int
	MemoryBytes, DiskBytes int64
}
type Limits struct {
	MaxConcurrent, MaxQueued, MaxRecords           int
	CPUs                                           int
	MemoryBytes, DiskBytes, OutputBytes, FileBytes int64
	Files                                          int
	MaxDuration                                    time.Duration
}
type ProvisionRequest struct {
	Scope          executionlease.Scope
	AbsoluteExpiry time.Time
	Resources      Resources
}
type RevocationRequest struct {
	OwnerUID, AttemptID string
	Generation          uint64
	Reason              string
}
type Phase string

const (
	Reserved       Phase = "reserved"
	Starting       Phase = "starting"
	Ready          Phase = "ready"
	Revoked        Phase = "revoked"
	Stopping       Phase = "stopping"
	Terminated     Phase = "terminated"
	CleanupPending Phase = "cleanup-pending"
	Gone           Phase = "gone"
	Failed         Phase = "failed"
)

type State struct {
	// ObservationFailed marks a synthetic fail-closed state, not supervisor evidence.
	ObservationFailed                  bool
	Phase                              Phase
	Revoked                            bool
	Generation                         uint64
	RevokedAt, TerminatedAt, CleanedAt time.Time
	Error                              string
}

// Ownership is an opaque, durably reserved ownership domain. Providers must bind
// token + directory to exact helper birth BEFORE trusted boot, then persist and
// independently acknowledge the physical VZ identity BEFORE guest transport or
// untrusted inputs are exposed. The public VZ API creates physical identity only
// during Start; an unacknowledged launch must remain quarantined. PID alone, process names, and an enumeration error never prove ownership
// or absence. Reap must fence concurrent/late Start before confirming absence.
type Ownership struct {
	Handle           Handle
	Token, Directory string
}
type Record struct {
	Version        int
	Ownership      Ownership
	Scope          executionlease.Scope
	AbsoluteExpiry time.Time
	Resources      Resources
	State          State
	DispatchIDs    []string
}
type Clock interface {
	Now() executionlease.ClockReading
}
type systemClock struct{ origin time.Time }

func (c systemClock) Now() executionlease.ClockReading {
	n := time.Now()
	return executionlease.ClockReading{Wall: n.Round(0), Monotonic: n.Sub(c.origin)}
}

// Worker methods refer to the PHYSICAL VM, not its helper process. Kill must be
// independent of worker RPC, guest, output, logging and disk queues, and fence
// any in-flight Start. Wait succeeds only with positive physical absence proof.
// Stop/Kill/Wait must be concurrency-safe. A helper crash must close WorkerLost.
type Worker interface {
	// Configure applies host-approved ceilings without booting. It must not change ownership.
	Configure(Resources) error
	Start(context.Context) error
	Stop(context.Context) error
	Kill() error
	Wait() error
}
type WorkerSpec struct {
	Ownership      Ownership
	Scope          executionlease.Scope
	AbsoluteExpiry time.Time
	Limits         Limits
	PublicKey      ed25519.PublicKey
	Parent         io.ReadCloser
	WorkerLost     <-chan struct{}
}

// SupervisorClient is implemented by a private IPC proxy in production. Its
// server MUST run separately from both broker and VM helper, retain an independent
// physical-kill capability, and run this package's verifier/watchdog. Open never
// boots. Parent EOF and worker loss are terminal; no reconnect revives a domain.
// The VM helper must ALSO enforce a local timer/parent pipe if the supervisor
// dies. Task 6 supplies this mutually monitored process topology and ownership
// persistence; an in-process Supervisor is only suitable for fake workers.
type SupervisorClient interface {
	ReserveOutput(int64) error
	ReserveFile(int64) error
	Challenge() (executionlease.RenewalRequest, error)
	Accept(context.Context, executionlease.Grant) error
	Start(context.Context, Resources) error
	Revoke(uint64)
	// Snapshot must mark synthetic observation failures with ObservationFailed;
	// a fail-closed result alone is not evidence that revocation was observed.
	Snapshot() State
	Await(context.Context) error
}

// Provider is trusted host configuration, never guest-selected. Open transfers
// ownership of Parent to the independent supervisor and supplies WorkerLost from
// its own process observation. Cleanup deletes only the verified ownership domain
// after physical absence; enumeration failures and Docker identities are errors.
type Provider interface {
	Open(context.Context, WorkerSpec) (SupervisorClient, error)
	// Reap is an independent recovery path. It must reject PID reuse/identity
	// mismatch, kill owned physical VMs, and confirm absence. Uncertainty is error.
	Reap(context.Context, Ownership) error
	Cleanup(context.Context, Ownership) error
}
type Config struct {
	Directory, InstallationID string
	PublicKey                 ed25519.PublicKey
	Limits                    Limits
	Provider                  Provider
	Clock                     Clock
}
