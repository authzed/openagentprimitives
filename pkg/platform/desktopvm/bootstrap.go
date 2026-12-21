package desktopvm

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Bootstrap owns private installation trust and a durable admission latch. It
// never repairs cluster objects on restart. An interrupted first provisioning or
// rotation requires explicit administrative reconciliation, not automatic replay.
// Callers must use an uncached API reader and serialize rotation with shutdown.
type Bootstrap struct {
	mu      sync.Mutex
	journal *journal // exclusive directory lock; execution records live elsewhere
	state   bootstrapState
}
type credentialEpoch struct{ UID, Version string }
type bootstrapState struct {
	Catalog                           string
	Phase                             string
	Disabled                          bool
	Installation, Namespace, Endpoint string
	Identity                          BridgeIdentity
	SigningSeed                       []byte
	AuthorityUID                      string
	AuthorityGeneration               int64
	Transport, Signing                credentialEpoch
}

func OpenBootstrap(dir string) (*Bootstrap, error) {
	_, priorDirErr := os.Lstat(dir)
	j, err := openJournal(dir)
	if err != nil {
		return nil, err
	}
	b := &Bootstrap{journal: j}
	path := filepath.Join(dir, "trust.json")
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if priorDirErr == nil {
			return nil, errors.Join(fmt.Errorf("existing execution trust directory has no identity; explicit reconciliation required"), j.close())
		}
		return b, nil
	}
	if err == nil && (!st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 64<<10) {
		err = fmt.Errorf("unsafe Desktop execution trust file")
	}
	if err != nil {
		return nil, errors.Join(err, j.close())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.Join(err, j.close())
	}
	dec := json.NewDecoder(io.LimitReader(f, 64<<10))
	dec.DisallowUnknownFields()
	err = dec.Decode(&b.state)
	var extra any
	if err == nil && dec.Decode(&extra) != io.EOF {
		err = fmt.Errorf("trailing trust data")
	}
	err = errors.Join(err, f.Close())
	if err == nil && (b.state.Installation == "" || len(b.state.SigningSeed) != ed25519.SeedSize) {
		err = fmt.Errorf("invalid Desktop execution trust")
	}
	if err != nil {
		return nil, errors.Join(err, j.close())
	}
	return b, nil
}
func (b *Bootstrap) Close() error { return b.journal.close() }
func (b *Bootstrap) save() error {
	data, err := json.Marshal(b.state)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(b.journal.dir, "trust-pending-")
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	if err = os.Rename(f.Name(), filepath.Join(b.journal.dir, "trust.json")); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	d, err := os.Open(b.journal.dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
func (b *Bootstrap) AuthorityKey() client.ObjectKey {
	return client.ObjectKey{Namespace: b.state.Namespace, Name: "desktop-execution-" + b.state.Installation}
}
func (b *Bootstrap) TransportKey() client.ObjectKey {
	k := b.AuthorityKey()
	k.Name += "-transport"
	return k
}
func (b *Bootstrap) SigningKey() client.ObjectKey {
	k := b.AuthorityKey()
	k.Name += "-signing"
	return k
}
func (b *Bootstrap) InstallationID() string   { return b.state.Installation }
func (b *Bootstrap) Identity() BridgeIdentity { return b.state.Identity }
func (b *Bootstrap) PublicKey() ed25519.PublicKey {
	return ed25519.NewKeyFromSeed(b.state.SigningSeed).Public().(ed25519.PublicKey)
}
func (b *Bootstrap) Initialized() bool { return b.state.Phase != "" }
func (b *Bootstrap) Disabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state.Disabled || b.state.Phase != "ready"
}
func (b *Bootstrap) transportData() map[string][]byte {
	return map[string][]byte{"ca.crt": b.state.Identity.CA, "tls.crt": b.state.Identity.ClientCertificate, "tls.key": b.state.Identity.ClientKey, "installation-id": []byte(b.state.Installation), "endpoint": []byte(b.state.Endpoint)}
}
func epoch(s *corev1.Secret) credentialEpoch {
	return credentialEpoch{string(s.UID), s.ResourceVersion}
}

// Provision is an explicit first-install transaction. Persisting "provisioning"
// BEFORE any API write ensures a crash can never recreate subsequently deleted
// trust. Create-only operations cannot overwrite another installation's objects.
func (b *Bootstrap) Provision(ctx context.Context, c client.Client, namespace, endpoint string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.Phase != "" {
		return fmt.Errorf("execution trust already initialized; incomplete provisioning requires explicit administrative reconciliation")
	}
	if c == nil || namespace == "" || endpoint == "" {
		return fmt.Errorf("execution provisioning configuration is incomplete")
	}
	identity, err := NewBridgeIdentity()
	if err != nil {
		return err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err = rand.Read(seed); err != nil {
		return err
	}
	id := make([]byte, 16)
	if _, err = rand.Read(id); err != nil {
		return err
	}
	b.state = bootstrapState{Phase: "provisioning", Disabled: true, Installation: hex.EncodeToString(id), Namespace: namespace, Endpoint: endpoint, Identity: identity, SigningSeed: seed}
	if err = b.save(); err != nil {
		return err
	}
	tk, sk, ak := b.TransportKey(), b.SigningKey(), b.AuthorityKey()
	transport := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: tk.Namespace, Name: tk.Name}, Data: b.transportData()}
	signing := corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: sk.Namespace, Name: sk.Name}, Data: map[string][]byte{"execution-signing-key": []byte(hex.EncodeToString(seed))}}
	authority := api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Namespace: ak.Namespace, Name: ak.Name}, Spec: api.SandboxExecutionAuthoritySpec{InstallationID: b.state.Installation, Enabled: true, TransportSecretName: tk.Name, SigningSecretName: sk.Name}}
	for _, o := range []client.Object{&transport, &signing, &authority} {
		if err = c.Create(ctx, o); err != nil {
			return fmt.Errorf("execution provisioning interrupted; admission remains closed: %w", err)
		}
	}
	b.state.Transport = epoch(&transport)
	b.state.Signing = epoch(&signing)
	b.state.AuthorityUID = string(authority.UID)
	b.state.AuthorityGeneration = authority.Generation
	b.state.Phase = "ready"
	b.state.Disabled = false
	if err = b.check(ctx, c); err != nil {
		b.state.Disabled = true
		return errors.Join(err, b.save())
	}
	return b.save()
}
func (b *Bootstrap) check(ctx context.Context, r client.Reader) error {
	if r == nil || b.state.Phase != "ready" {
		return fmt.Errorf("execution trust incomplete; explicit administrative reconciliation required")
	}
	var a api.SandboxExecutionAuthority
	if err := r.Get(ctx, b.AuthorityKey(), &a); err != nil {
		return err
	}
	if !a.DeletionTimestamp.IsZero() || !a.Spec.Enabled || string(a.UID) != b.state.AuthorityUID || a.Generation != b.state.AuthorityGeneration || a.Spec.InstallationID != b.state.Installation || a.Spec.TransportSecretName != b.TransportKey().Name || a.Spec.SigningSecretName != b.SigningKey().Name {
		return fmt.Errorf("execution authority changed or disabled; explicit reauthorization required")
	}
	var transport, signing corev1.Secret
	if err := r.Get(ctx, b.TransportKey(), &transport); err != nil {
		return err
	}
	if err := r.Get(ctx, b.SigningKey(), &signing); err != nil {
		return err
	}
	if transport.UID == "" || signing.UID == "" || transport.ResourceVersion == "" || signing.ResourceVersion == "" || !transport.DeletionTimestamp.IsZero() || !signing.DeletionTimestamp.IsZero() || epoch(&transport) != b.state.Transport || epoch(&signing) != b.state.Signing || !reflect.DeepEqual(transport.Data, b.transportData()) || !bytes.Equal(signing.Data["execution-signing-key"], []byte(hex.EncodeToString(b.state.SigningSeed))) {
		return fmt.Errorf("execution credential epoch changed; explicit reauthorization required")
	}
	return nil
}

// Check performs fresh reads of both credentials and authority, including their
// UID/version epochs. Failure latches the host closed even if the API recovers.
// The caller must immediately fan out physical revocation before closing streams.
func (b *Bootstrap) Check(ctx context.Context, r client.Reader) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.Disabled {
		return fmt.Errorf("Desktop execution admission disabled; stop/cleanup and explicit reset required")
	}
	if err := b.check(ctx, r); err != nil {
		b.state.Disabled = true
		return err
	}
	return nil
}
func (b *Bootstrap) Disable() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.Disabled = true
	return b.save()
}

// Rotate must be called only after the caller confirms every broker record Gone
// with physical termination and cleanup evidence. It requires the OLD pinned
// trust still enabled and unchanged. It cannot repair deleted/changed credentials.
// It updates the existing transport Secret with its UID and RV preconditions;
// a conflict or interrupted write leaves admission persistently closed.
func (b *Bootstrap) Rotate(ctx context.Context, c client.Client) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rotateLocked(ctx, c, b.state.Endpoint)
}

// RotateEndpoint retargets a stopped installation after its owned control VM
// receives a new private DHCP address. The old credential epoch must still be
// pinned, and the caller must already have confirmed all execution guests Gone.
func (b *Bootstrap) RotateEndpoint(ctx context.Context, c client.Client, endpoint string) error {
	address, err := netip.ParseAddrPort(strings.TrimPrefix(endpoint, "https://"))
	if !strings.HasPrefix(endpoint, "https://") || err != nil || !address.Addr().Is4() || !address.Addr().IsPrivate() || address.Port() != 5053 || endpoint != "https://"+address.String() {
		return fmt.Errorf("execution relay endpoint must be a canonical private IPv4 address on TCP 5053")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rotateLocked(ctx, c, endpoint)
}

func (b *Bootstrap) rotateLocked(ctx context.Context, c client.Client, endpoint string) error {
	if !b.state.Disabled {
		return fmt.Errorf("stop and confirm cleanup before execution reset")
	}
	if err := b.check(ctx, c); err != nil {
		return err
	}
	var s corev1.Secret
	if err := c.Get(ctx, b.TransportKey(), &s); err != nil {
		return err
	}
	if epoch(&s) != b.state.Transport {
		return fmt.Errorf("transport changed during reset")
	}
	identity, err := NewBridgeIdentity()
	if err != nil {
		return err
	}
	b.state.Phase = "rotating"
	b.state.Endpoint = endpoint
	if err = b.save(); err != nil {
		return err
	}
	b.state.Identity = identity
	s.Data = b.transportData()
	if err = c.Update(ctx, &s); err != nil {
		return fmt.Errorf("execution rotation interrupted; explicit reconciliation required: %w", err)
	}
	b.state.Transport = epoch(&s)
	b.state.Phase = "ready"
	if err = b.check(ctx, c); err != nil {
		return errors.Join(err, b.save())
	}
	b.state.Disabled = false
	return b.save()
}

// Stop fans out physical revocation before attempting a durable host latch.
// Persistence errors must never short-circuit containment or cleanup.
func (b *Bootstrap) Stop(ctx context.Context, bridge *Bridge) error {
	revokeErr := bridge.RevokeInstallation(ctx, "local installation stop")
	persistErr := b.Disable()
	return errors.Join(revokeErr, persistErr, bridge.CleanupAll(ctx))
}

// BindCatalog pins all effective host policy/limits alongside installation trust.
func (b *Bootstrap) BindCatalog(catalog string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if catalog == "" || b.state.Phase != "ready" {
		return fmt.Errorf("ready trust and explicit catalog required")
	}
	if b.state.Catalog != "" && b.state.Catalog != catalog {
		return fmt.Errorf("persisted Desktop execution catalog changed; new installation required")
	}
	b.state.Catalog = catalog
	return b.save()
}

// CheckPinned validates the existing authority and credentials read-only. It
// cannot authorize any transport on its own: only the live local-stop binding
// may use it while Disabled. Restart still uses Check and rejects Disabled.
func (b *Bootstrap) CheckPinned(ctx context.Context, r client.Reader) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.check(ctx, r)
}
