package executionlease

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type KubernetesAuthority struct {
	Client client.Client
	// Reader MUST be the uncached APIReader in production.
	Reader       client.Reader
	Installation client.ObjectKey
	// Check must freshly verify owner, policy, holds (including released evidence),
	// tool standing and credential standing; an absent checker denies issuance.
	Check func(context.Context, RenewalRequest) error
}

// ObserveInstallation commits the latest installation/credential observation.
// Both transport and signing credentials are durable epoch inputs.
// ResourceVersion is deliberately included: even a rotation BACK to an earlier
// credential between polls must fence old attempts. Metadata edits conservatively
// fence too. The digest is diagnostic identity, never credential material.
func (a *KubernetesAuthority) ObserveInstallation(ctx context.Context) (*api.SandboxExecutionAuthority, error) {
	if a == nil || a.Client == nil || a.Reader == nil || a.Installation.Name == "" || a.Installation.Namespace == "" {
		return nil, fmt.Errorf("execution authority is not configured")
	}
	var install api.SandboxExecutionAuthority
	if err := a.Reader.Get(ctx, a.Installation, &install); err != nil {
		return nil, err
	}
	desired := api.SandboxExecutionAuthorityStatus{ObservedGeneration: install.Generation, AuthorityGeneration: install.Status.AuthorityGeneration, Enabled: install.Spec.Enabled && install.DeletionTimestamp.IsZero()}
	for _, credential := range []struct {
		name         string
		uid, version *string
		digest       *string
	}{
		{install.Spec.TransportSecretName, &desired.CredentialUID, &desired.CredentialVersion, &desired.CredentialDigest},
		{install.Spec.SigningSecretName, &desired.SigningCredentialUID, &desired.SigningCredentialVersion, nil},
	} {
		if credential.name == "" {
			desired.Enabled = false
			continue
		}
		var secret corev1.Secret
		err := a.Reader.Get(ctx, client.ObjectKey{Namespace: install.Namespace, Name: credential.name}, &secret)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		if err != nil || !secret.DeletionTimestamp.IsZero() || len(secret.Data) == 0 {
			desired.Enabled = false
			continue
		}
		*credential.uid = string(secret.UID)
		*credential.version = secret.ResourceVersion
		if credential.digest != nil {
			data, err := json.Marshal(secret.Data)
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(data)
			*credential.digest = hex.EncodeToString(sum[:])
		}
	}
	if desired != install.Status || desired.AuthorityGeneration == 0 {
		if desired.AuthorityGeneration == math.MaxInt64 {
			return nil, fmt.Errorf("authority generation exhausted")
		}
		desired.AuthorityGeneration++
		install.Status = desired
		if err := a.Client.Status().Update(ctx, &install); err != nil {
			return nil, err
		}
	}
	return &install, nil
}
func LeaseName(s Scope) string {
	sum := sha256.Sum256([]byte(s.ToolCallUID + "\x00" + s.AttemptID))
	return "execution-" + hex.EncodeToString(sum[:20])
}
func (a *KubernetesAuthority) Advance(ctx context.Context, r RenewalRequest) (uint64, uint64, error) {
	if a == nil || a.Check == nil {
		return 0, 0, fmt.Errorf("missing fresh execution standing checker")
	}
	if !r.AbsoluteExpiry.Equal(r.AbsoluteExpiry.Truncate(time.Second)) {
		return 0, 0, fmt.Errorf("durable execution expiry requires whole seconds")
	}
	if err := r.Scope.Validate(); err != nil {
		return 0, 0, err
	}
	install, err := a.ObserveInstallation(ctx)
	if err != nil {
		return 0, 0, err
	}
	if install.Spec.InstallationID != r.Scope.InstallationID || !install.Status.Enabled {
		return 0, 0, fmt.Errorf("installation execution disabled")
	}
	var lease api.SandboxExecutionLease
	key := client.ObjectKey{Namespace: install.Namespace, Name: LeaseName(r.Scope)}
	created := false
	err = a.Reader.Get(ctx, key, &lease)
	if apierrors.IsNotFound(err) {
		lease = api.SandboxExecutionLease{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Spec: api.SandboxExecutionLeaseSpec{AuthorityName: install.Name, Scope: api.ExecutionScope(r.Scope), AbsoluteExpiry: metav1.NewTime(r.AbsoluteExpiry)}}
		created = true
		if err = a.Client.Create(ctx, &lease); err != nil {
			return 0, 0, err
		}
	} else if err != nil {
		return 0, 0, err
	}
	if lease.Spec.AuthorityName != install.Name || lease.Spec.Scope != api.ExecutionScope(r.Scope) || !lease.Spec.AbsoluteExpiry.Time.Equal(r.AbsoluteExpiry) {
		return 0, 0, fmt.Errorf("immutable execution scope mismatch")
	}
	if !created && lease.Status.AuthorityGeneration == 0 {
		return 0, 0, a.revoke(ctx, &lease, "incomplete initial authority binding")
	}
	if lease.Status.Revoked {
		return 0, 0, fmt.Errorf("execution revoked: %s", lease.Status.Reason)
	}
	if lease.Status.AuthorityGeneration != 0 && (lease.Status.AuthorityGeneration != install.Status.AuthorityGeneration || lease.Status.InstallationUID != string(install.UID)) {
		return 0, 0, a.revoke(ctx, &lease, "installation authority changed")
	}
	if err := a.Check(ctx, r); err != nil {
		return 0, 0, a.revoke(ctx, &lease, err.Error())
	}
	// CAS the installation too, serializing grants with the authority controller.
	// A disable or credential rotation races at most the check-start lease bound.
	if err := a.Client.Status().Update(ctx, install); err != nil {
		return 0, 0, err
	}
	if lease.Status.Sequence == math.MaxInt64 {
		return 0, 0, fmt.Errorf("execution sequence exhausted")
	}
	lease.Status.InstallationUID = string(install.UID)
	lease.Status.AuthorityGeneration = install.Status.AuthorityGeneration
	lease.Status.Sequence++
	if err := a.Client.Status().Update(ctx, &lease); err != nil {
		return 0, 0, err
	}
	return uint64(lease.Status.AuthorityGeneration), uint64(lease.Status.Sequence), nil
}
func (a *KubernetesAuthority) revoke(ctx context.Context, lease *api.SandboxExecutionLease, reason string) error {
	lease.Status.Revoked = true
	if lease.Status.AuthorityGeneration < math.MaxInt64 {
		lease.Status.AuthorityGeneration++
	}
	lease.Status.Reason = reason
	if err := a.Client.Status().Update(ctx, lease); err != nil {
		return err
	}
	return fmt.Errorf("execution revoked: %s", reason)
}
