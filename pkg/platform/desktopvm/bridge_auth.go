package desktopvm

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"time"
)

// BridgeIdentity is installation transport material, never an execution grant.
// Provision it through the same private host-file/Kubernetes Secret custody as
// other OAP service identities. Never write it to an experiment disk or journal.
// Rotation replaces the entire identity after revoking the old authority; old
// connections and old attempts cannot be adopted by the replacement.
type BridgeIdentity struct {
	CA, ServerCertificate, ServerKey, ClientCertificate, ClientKey []byte
}

// NewBridgeIdentity follows the installation-local certificate provisioning
// pattern in platform/nats. The CA signing key is discarded after issuance.
func NewBridgeIdentity() (BridgeIdentity, error) {
	var out BridgeIdentity
	now := time.Now()
	serial := func() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) }
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return out, err
	}
	n, err := serial()
	if err != nil {
		return out, err
	}
	ca := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: "OAP Desktop execution transport"}, NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		return out, err
	}
	out.CA = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	issue := func(server bool) ([]byte, []byte, error) {
		p, k, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return nil, nil, e
		}
		sn, e := serial()
		if e != nil {
			return nil, nil, e
		}
		cert := &x509.Certificate{SerialNumber: sn, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		if server {
			cert.DNSNames = []string{"desktop-execution"}
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		d, e := x509.CreateCertificate(rand.Reader, cert, ca, p, key)
		if e != nil {
			return nil, nil, e
		}
		kd, e := x509.MarshalPKCS8PrivateKey(k)
		if e != nil {
			return nil, nil, e
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), nil
	}
	out.ServerCertificate, out.ServerKey, err = issue(true)
	if err != nil {
		return BridgeIdentity{}, err
	}
	out.ClientCertificate, out.ClientKey, err = issue(false)
	return out, err
}

func (i BridgeIdentity) ClientTLSConfig() (*tls.Config, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(i.CA) {
		return nil, fmt.Errorf("invalid bridge CA")
	}
	cert, err := tls.X509KeyPair(i.ClientCertificate, i.ClientKey)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "desktop-execution", Certificates: []tls.Certificate{cert}}, nil
}

// BridgeAuthority pins the exact provisioned client, rather than accepting a
// caller-supplied installation string or every certificate issued by a CA.
// Revoke is a one-way transport latch. Desktop integration MUST call
// Bridge.RevokeInstallation when the authoritative transport Secret
// UID/resourceVersion or authority epoch changes, to stop computation as well.
type BridgeAuthority struct {
	mu           sync.Mutex
	installation string
	fingerprint  [32]byte
	config       *tls.Config
	revoked      bool
	connections  map[net.Conn]struct{}
}

func NewBridgeAuthority(installation string, i BridgeIdentity) (*BridgeAuthority, error) {
	if installation == "" {
		return nil, fmt.Errorf("trusted installation is required")
	}
	server, err := tls.X509KeyPair(i.ServerCertificate, i.ServerKey)
	if err != nil {
		return nil, err
	}
	client, err := tls.X509KeyPair(i.ClientCertificate, i.ClientKey)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(i.CA) {
		return nil, fmt.Errorf("invalid bridge CA")
	}
	a := &BridgeAuthority{installation: installation, fingerprint: sha256.Sum256(client.Certificate[0]), connections: map[net.Conn]struct{}{}}
	a.config = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{server}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, VerifyConnection: a.Verify}
	return a, nil
}
func (a *BridgeAuthority) TLSConfig() *tls.Config { return a.config.Clone() }
func (a *BridgeAuthority) Verify(s tls.ConnectionState) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.revoked || len(s.VerifiedChains) == 0 || len(s.PeerCertificates) != 1 || sha256.Sum256(s.PeerCertificates[0].Raw) != a.fingerprint {
		return fmt.Errorf("execution bridge credential denied")
	}
	return nil
}

// Track/Untrack must be wired into the host server connection lifecycle.
// Tracking begins before TLS authentication, so revocation also fences handshakes.
func (a *BridgeAuthority) Track(c net.Conn) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.revoked {
		return fmt.Errorf("execution bridge credential revoked")
	}
	a.connections[c] = struct{}{}
	return nil
}
func (a *BridgeAuthority) Untrack(c net.Conn) { a.mu.Lock(); delete(a.connections, c); a.mu.Unlock() }

// latchRevocation denies admission before any potentially slow transport I/O.
func (a *BridgeAuthority) latchRevocation() map[net.Conn]struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revoked = true
	conns := a.connections
	a.connections = map[net.Conn]struct{}{}
	return conns
}
func closeBridgeConnections(conns map[net.Conn]struct{}) error {
	var err error
	for c := range conns {
		err = errors.Join(err, c.Close())
	}
	return err
}
func (a *BridgeAuthority) Revoke() error { return closeBridgeConnections(a.latchRevocation()) }
