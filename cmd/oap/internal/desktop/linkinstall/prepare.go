// Package linkinstall is the platform-neutral core between "an oap:// install
// link arrived" and "the user approved these exact bytes". Ordering is the
// security property: the allowlist is checked with zero I/O, the ref is then
// verified (pinned sources) or resolved (others) to a digest, the pull is by
// that digest, and the dialog is shown only for bytes whose digest matches.
package linkinstall

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"strings"

	"oras.land/oras-go/v2/registry"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/desktop"
	"github.com/authzed/openagentprimitives/pkg/platform/oap"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/oci"
	"github.com/authzed/openagentprimitives/pkg/platform/oap/trustedkeys"
)

var (
	// ErrNotAllowed means the ref is outside every configured install source.
	ErrNotAllowed = errors.New("ref is not under an allowed install source")
	// ErrCancelled means the user declined the confirmation dialog.
	ErrCancelled = errors.New("install cancelled by user")
	// ErrDigestMismatch means the pulled content is not the verified/resolved
	// digest, or a ref that names a digest resolved to a different one.
	ErrDigestMismatch = errors.New("pulled digest differs from the verified digest")
	// ErrInvalidSource means a configured install source is malformed, so
	// the allowlist itself cannot be evaluated and no link is installed: a
	// bad list is never read as "use the default". The error is an
	// *InvalidSourceError naming the entry.
	ErrInvalidSource = errors.New("invalid install source")
	// ErrInvalidRef means the link's ref is not a usable OCI reference.
	ErrInvalidRef = errors.New("invalid OCI reference")
	// ErrTrustedKey means the embedded signing key could not be loaded.
	ErrTrustedKey = errors.New("trusted signing key unavailable")
	// ErrConfirmFailed means the approval dialog could not be shown; nothing
	// was approved, but the user did not decline either.
	ErrConfirmFailed = errors.New("install approval dialog failed")
)

// NotAllowedError is ErrNotAllowed, saying how the answer was reached.
//
// RefParsed is true when the ref was matched against at least one configured
// install source, which parses it as a registry reference. With no source
// configured, the allowlist covers nothing and answers without looking at the
// ref, so it is false: the ref is then exactly what the link carried, which is
// whatever a web page put there. A caller that shows the ref reads this rather
// than inferring it from the order Prepare does things in.
type NotAllowedError struct {
	RefParsed bool
}

func (e *NotAllowedError) Error() string { return ErrNotAllowed.Error() }

func (e *NotAllowedError) Unwrap() error { return ErrNotAllowed }

// InvalidSourceError is a malformed install-source entry, by prefix as
// stored, so the refusal can say which entry to fix. It is ErrInvalidSource.
type InvalidSourceError struct {
	Prefix string
	Err    error
}

func (e *InvalidSourceError) Error() string {
	return fmt.Sprintf("%s %q: %v", ErrInvalidSource, e.Prefix, e.Err)
}

func (e *InvalidSourceError) Unwrap() []error { return []error{ErrInvalidSource, e.Err} }

// Prompt is what the user is asked to approve.
type Prompt struct {
	Ref, Digest string
	Verified    bool
	Bundle      *oap.Bundle
}

// Deps are the side-effecting collaborators, injected so Prepare is testable
// and platform-neutral.
type Deps struct {
	Sources []desktop.InstallSource
	Resolve func(ctx context.Context, ref string) (string, error)
	Verify  func(ctx context.Context, ref string, pub crypto.PublicKey) (string, error)
	Pull    func(ctx context.Context, pinnedRef string) ([]byte, string, error)
	// Confirm asks the user to approve p. A non-nil error means the dialog
	// itself failed (approved is then ignored); it is not a decline.
	Confirm func(Prompt) (approved bool, err error)
}

// Prepare fetches and gets approval for ref, returning the approved bundle
// bytes. Every refusal wraps a sentinel or the underlying error and names ref.
func Prepare(ctx context.Context, ref string, d Deps) ([]byte, Prompt, error) {
	if d.Resolve == nil || d.Verify == nil || d.Pull == nil || d.Confirm == nil {
		return nil, Prompt{}, fmt.Errorf("install %q: misconfigured dependencies (nil Resolve/Verify/Pull/Confirm)", ref)
	}
	// Validate every source first, so a remaining AllowedSource error is
	// about the ref and each failure can be reported as what it is.
	for _, src := range d.Sources {
		if err := oci.ValidatePrefix(src.Prefix); err != nil {
			return nil, Prompt{}, fmt.Errorf("install source check for %q: %w", ref, &InvalidSourceError{Prefix: src.Prefix, Err: err})
		}
	}
	_, ok, err := desktop.AllowedSource(d.Sources, ref)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("install source check for %q: %w: %w", ref, ErrInvalidRef, err)
	}
	if !ok {
		return nil, Prompt{}, fmt.Errorf("%q: %w", ref, &NotAllowedError{RefParsed: len(d.Sources) > 0})
	}

	// Any error from RequiredKey is a refusal, even if it also reported pinned.
	pub, pinned, err := trustedkeys.RequiredKey(ref)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("trusted key lookup for %q: %w: %w", ref, ErrTrustedKey, err)
	}

	var digest string
	if pinned {
		digest, err = d.Verify(ctx, ref, pub)
		if err != nil {
			return nil, Prompt{}, fmt.Errorf("verify %q: %w", ref, err)
		}
	} else {
		digest, err = d.Resolve(ctx, ref)
		if err != nil {
			return nil, Prompt{}, fmt.Errorf("resolve %q: %w", ref, err)
		}
	}

	// A ref that already names a digest must resolve to exactly that digest;
	// otherwise the bytes approved would not be the bytes the link named.
	if named, ok := namedDigest(ref); ok && named != digest {
		return nil, Prompt{}, fmt.Errorf("%q: names %s but resolved to %s: %w", ref, named, digest, ErrDigestMismatch)
	}

	pinnedRef, err := oci.PinnedRef(ref, digest)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("pin %q: %w", ref, err)
	}
	raw, pulled, err := d.Pull(ctx, pinnedRef)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("pull %q: %w", ref, err)
	}
	if pulled != digest {
		return nil, Prompt{}, fmt.Errorf("%q: pulled %s, expected %s: %w", ref, pulled, digest, ErrDigestMismatch)
	}
	bundle, err := oap.Unpack(raw)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("unpack %q: %w", ref, err)
	}

	p := Prompt{Ref: ref, Digest: digest, Verified: pinned, Bundle: bundle}
	approved, err := d.Confirm(p)
	if err != nil {
		return nil, Prompt{}, fmt.Errorf("%q: %w: %w", ref, ErrConfirmFailed, err)
	}
	if !approved {
		return nil, Prompt{}, fmt.Errorf("%q: %w", ref, ErrCancelled)
	}
	return raw, p, nil
}

// namedDigest returns the digest ref is addressed by, if it is addressed by
// one ("host/repo@sha256:…") rather than a tag.
func namedDigest(ref string) (string, bool) {
	parsed, err := registry.ParseReference(ref)
	if err != nil {
		return "", false
	}
	d, err := parsed.Digest()
	if err != nil {
		return "", false
	}
	return d.String(), true
}

// DialogText renders the confirmation dialog. Source, digest and signature
// status come first; bundle-supplied text strictly follows them.
func DialogText(p Prompt) (title, message string) {
	sig := "not verified"
	if p.Verified {
		sig = "verified (OAP agents key)"
	}
	short := strings.TrimPrefix(p.Digest, "sha256:")
	if len(short) > 12 {
		short = short[:12]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Source: %s\nDigest: %s\nSignature: %s\n\n", p.Ref, short, sig)
	if p.Bundle != nil && p.Bundle.Manifest != nil {
		a := p.Bundle.Manifest.Agent
		name := a.DisplayName
		if name == "" {
			name = a.Name
		}
		fmt.Fprintf(&b, "Agent: %s v%s", desktop.FlattenDialogText(name, maxNameRunes), desktop.FlattenDialogText(a.Version, maxNameRunes))
		if d := desktop.FlattenDialogText(a.Description, maxDescRunes); d != "" {
			fmt.Fprintf(&b, "\nDescription: %s", d)
		}
	}
	return "Install agent?", b.String()
}

const (
	maxNameRunes = 80
	maxDescRunes = 300
)
