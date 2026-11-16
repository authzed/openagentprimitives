package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"k8s.io/apimachinery/pkg/types"
	"os"
	"strings"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	desktopkind "github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/desktopvm"
	jose "github.com/go-jose/go-jose/v4"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Configuration is opt-in, so non-invocation clusters need neither resources nor
// keys. Task 8 provisions the authority/bridge and pins the public key on the host.
// The signing seed follows the existing OAP hex-encoded Ed25519 seed pattern and
// is read only by the operator; it is never included in invocation requests.
func executionAuthorityConfig(ctx context.Context, reader client.Reader) (client.ObjectKey, jose.Signer, error) {
	ref := os.Getenv("AP_EXECUTION_AUTHORITY")
	secretName := os.Getenv("AP_EXECUTION_SIGNING_SECRET")
	if ref == "" && secretName == "" {
		return client.ObjectKey{}, nil, nil
	}
	parts := strings.Split(ref, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || secretName == "" || reader == nil {
		return client.ObjectKey{}, nil, fmt.Errorf("execution authority requires namespace/name and signing Secret configuration")
	}
	key := client.ObjectKey{Namespace: parts[0], Name: parts[1]}
	var installation api.SandboxExecutionAuthority
	if err := reader.Get(ctx, key, &installation); err != nil {
		return key, nil, err
	}
	if installation.Spec.SigningSecretName != secretName {
		return key, nil, fmt.Errorf("issuer signing Secret does not match durable installation authority")
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: secretName}, &secret); err != nil {
		return key, nil, err
	}
	seed, err := hex.DecodeString(string(secret.Data["execution-signing-key"]))
	if err != nil || len(seed) != ed25519.SeedSize {
		return key, nil, fmt.Errorf("execution-signing-key must be a hex-encoded Ed25519 seed")
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: ed25519.NewKeyFromSeed(seed)}, nil)
	if err != nil {
		return key, nil, err
	}
	return key, &standingExecutionSigner{Signer: signer, Reader: reader, Key: client.ObjectKeyFromObject(&secret), UID: secret.UID, Version: secret.ResourceVersion, Authority: key, AuthorityUID: installation.UID}, nil
}

// A process retaining a private key must not outlive deletion/rotation of its
// trusted issuer credential. Conservative RV fencing includes rotate-back and
// metadata-only updates, just like installation transport credentials.
type standingExecutionSigner struct {
	jose.Signer
	Reader       client.Reader
	Key          client.ObjectKey
	UID          types.UID
	Version      string
	Authority    client.ObjectKey
	AuthorityUID types.UID
}

func (s *standingExecutionSigner) Sign(payload []byte) (*jose.JSONWebSignature, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var installation api.SandboxExecutionAuthority
	if err := s.Reader.Get(ctx, s.Authority, &installation); err != nil {
		return nil, err
	}
	if installation.UID != s.AuthorityUID || installation.Spec.SigningSecretName != s.Key.Name {
		return nil, fmt.Errorf("execution issuer installation binding changed")
	}
	var current corev1.Secret
	if err := s.Reader.Get(ctx, s.Key, &current); err != nil {
		return nil, err
	}
	if current.UID != s.UID || current.ResourceVersion != s.Version || !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("execution issuer signing authority changed")
	}
	return s.Signer.Sign(payload)
}

func desktopExecutionFactories(ctx context.Context, reader client.Reader) (map[string]func(sandboxkinds.Deps) (sandboxkinds.Runtime, error), error) {
	ref := os.Getenv("AP_DESKTOP_EXECUTION_BRIDGE_SECRET")
	if ref == "" {
		return nil, nil
	}
	parts := strings.Split(ref, "/")
	authority := strings.Split(os.Getenv("AP_EXECUTION_AUTHORITY"), "/")
	if len(parts) != 2 || len(authority) != 2 {
		return nil, fmt.Errorf("Desktop execution requires namespace/name Secret and authority references")
	}
	rt, err := desktopkind.RuntimeFromSecret(ctx, reader, client.ObjectKey{Namespace: authority[0], Name: authority[1]}, client.ObjectKey{Namespace: parts[0], Name: parts[1]})
	if err != nil {
		return nil, err
	}
	return map[string]func(sandboxkinds.Deps) (sandboxkinds.Runtime, error){desktopkind.Name: func(sandboxkinds.Deps) (sandboxkinds.Runtime, error) { return rt, nil }}, nil
}
