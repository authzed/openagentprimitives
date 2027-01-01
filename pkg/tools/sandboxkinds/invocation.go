package sandboxkinds

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// InvocationRuntime is the optional fresh-attempt provisioning API. Implementers
// must also implement FileTransferer and RevocableRuntime. Every operation on an
// invocation handle is bounded by the frozen AbsoluteDeadline, independently of
// revocable short-lived execution authorization. EnsureInvocation MUST recover
// the same attempt after lost status writes, reject changed owner/policy/request,
// and never reprovision a destroyed or revoked attempt. No warm adoption,
// saved-state restore or writable state shared between attempts is permitted.
type InvocationRuntime interface {
	EnsureInvocation(context.Context, InvocationRequest) (Handle, error)
	// RecoverInvocation reserves or looks up a stable logical attempt handle, never
	// boots a guest. Revoke/Teardown must durably fence this handle even before
	// EnsureInvocation starts; a late Ensure must honor its tombstone.
	RecoverInvocation(context.Context, InvocationIdentity) (Handle, error)
}

// InvocationIdentity is sufficient to recover and fence an attempt after its
// parent bundle disappears. EnsureInvocation returns the same logical handle;
// physical VM/actor identifiers remain private to the provider.
type InvocationIdentity struct {
	ToolCallUID  types.UID
	OwnerUID     types.UID
	AttemptID    string
	PolicyDigest string
}

// InvocationRequest carries frozen intent, never credentials or execution grants.
// Callers must validate it before provisioning; runtimes must fail closed too.
type InvocationRequest struct {
	EnsureRequest
	ToolCallUID types.UID
	// OwnerUID is the owning AgentSession UID, not the bundle SpiceboxSession UID.
	OwnerUID         types.UID
	AttemptID        string
	PolicyDigest     string
	AbsoluteDeadline time.Time
}

// RevocableRuntime acknowledges a durable revoke latch; success does not mean
// the process has terminated. Status must separately report termination/cleanup.
// Revocation fences provisioning, closes operations and streams, and terminates
// without guest cooperation. Teardown remains available after revocation.
type RevocableRuntime interface {
	Revoke(context.Context, Handle, RevocationRequest) error
}

// RevocationRequest fences one owner/attempt at a monotonic authority generation.
// Older/replayed generations cannot clear a latch; hold release never revives it.
type RevocationRequest struct {
	OwnerUID            types.UID
	AttemptID           string
	AuthorityGeneration uint64
	Reason              string
}

// Validate checks backend-neutral admission requirements. It does not classify
// arbitrary env values as credentials, validate backend config, or check a
// ToolCall's credential descriptors; those checks belong to their consumers.
// Expired deadlines remain valid recovery requests: runtimes must reconcile
// termination/cleanup without granting them further execution time.
func (r InvocationRequest) Validate() error {
	for _, field := range []struct{ name, value string }{
		{"ToolCallUID", string(r.ToolCallUID)}, {"OwnerUID", string(r.OwnerUID)},
		{"AttemptID", r.AttemptID}, {"PolicyDigest", r.PolicyDigest},
	} {
		if field.value == "" {
			return fmt.Errorf("invocation requires %s", field.name)
		}
	}
	if r.AbsoluteDeadline.IsZero() || r.AbsoluteDeadline.Year() < 1 || r.AbsoluteDeadline.Year() > 9999 {
		return fmt.Errorf("invocation requires a finite absolute deadline")
	}
	return ValidateInvocationConfiguration(r.EnsureRequest)
}

// ValidateInvocationConfiguration checks configuration without reserving or booting
// an attempt. Invocation bundles use it for configuration-only readiness.
func ValidateInvocationConfiguration(r EnsureRequest) error {
	if r.Class.EffectiveExecutionLifetime() != v1alpha1.SandboxLifetimeInvocation {
		return fmt.Errorf("invocation requires Invocation lifetime")
	}
	if err := validateInvocationClass(r.Class); err != nil {
		return err
	}
	if r.Session == nil {
		return fmt.Errorf("invocation requires Session")
	}
	spec := r.Session.Spec
	if spec.Workspace.Mode != v1alpha1.WorkspaceIsolated || spec.Workspace.SharedClaimName != "" {
		return fmt.Errorf("invocation requires an isolated workspace without a shared claim")
	}
	if spec.Agent != "" {
		return fmt.Errorf("invocation cannot expose session agent credentials")
	}
	if len(spec.Mounts) > 0 || len(spec.SkillBundles) > 0 {
		return fmt.Errorf("invocation session mounts are unsupported; use bounded artifact transfer")
	}
	return nil
}

// InvocationObservation carries provider-confirmed host-side lifecycle facts.
// A nil timestamp is unknown or not yet confirmed. Closing exec or acknowledging
// Revoke proves neither termination nor cleanup. CleanupCompletedAt may be set
// only after host termination is confirmed; CleanupError keeps uncertain or
// failed destruction visible while cleanup is retried.
type InvocationObservation struct {
	RevokedAt          *time.Time
	TerminatedAt       *time.Time
	CleanupCompletedAt *time.Time
	CleanupError       string
}

// ValidateInvocationRuntime enforces optional lifecycle/transfer contracts at the
// consumer boundary, including direct-runtime tests that bypass kind validation.
func ValidateInvocationRuntime(rt Runtime) error {
	if _, ok := rt.(InvocationRuntime); !ok {
		return fmt.Errorf("runtime lacks invocation recovery/provisioning")
	}
	if _, ok := rt.(RevocableRuntime); !ok {
		return fmt.Errorf("runtime lacks durable revocation")
	}
	if _, ok := rt.(FileTransferer); !ok {
		return fmt.Errorf("runtime lacks native file transfer")
	}
	return nil
}
