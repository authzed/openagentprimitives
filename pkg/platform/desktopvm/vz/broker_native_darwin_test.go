//go:build darwin && arm64 && cgo

package vz

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNativeBrokerProcess(t *testing.T) {
	root := os.Getenv("OAP_DESKTOP_VM_TEST_BROKER_CHILD")
	if root == "" {
		t.Skip("owned broker subprocess only")
	}
	p, e := New(Config{WorkerPath: os.Getenv("OAP_DESKTOP_VM_TEST_WORKER"), Image: Image{os.Getenv("OAP_DESKTOP_VM_TEST_IMAGE"), os.Getenv("OAP_DESKTOP_VM_TEST_DIGEST")}, VsockPort: 5052})
	require.NoError(t, e)
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, e)
	signer, e := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	require.NoError(t, e)
	b, e := desktopvm.NewBroker(desktopvm.Config{Directory: filepath.Join(root, "journal"), InstallationID: "canary", PublicKey: pub, Limits: desktopvm.Limits{MaxQueued: 1, MaxRecords: 10, CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: 4 << 30, OutputBytes: 1 << 20, FileBytes: 1 << 20, Files: 32, MaxDuration: 2 * time.Minute}, Provider: p})
	require.NoError(t, e)
	scope := executionlease.Scope{InstallationID: "canary", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
	h, e := b.Recover(context.Background(), scope)
	require.NoError(t, e)
	expiry := time.Now().Add(90 * time.Second)
	var seq uint64
	renew := func() error {
		req, e := b.ExecutionChallenge(context.Background(), h, scope, expiry)
		if e != nil {
			return e
		}
		seq++
		now := time.Now()
		data, e := json.Marshal(executionlease.Claims{RenewalRequest: req, Generation: 1, Sequence: seq, IssuedAt: now, ExpiresAt: now.Add(10 * time.Second)})
		if e != nil {
			return e
		}
		signed, e := signer.Sign(data)
		if e != nil {
			return e
		}
		token, e := signed.CompactSerialize()
		if e != nil {
			return e
		}
		return b.AcceptExecutionGrant(context.Background(), h, executionlease.Grant{Signed: token})
	}
	require.NoError(t, renew())
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if e := renew(); e != nil {
				return
			}
		}
	}()
	_, e = b.Ensure(context.Background(), desktopvm.ProvisionRequest{Scope: scope, AbsoluteExpiry: expiry, Resources: desktopvm.Resources{CPUs: 1, MemoryBytes: 512 << 20, DiskBytes: 4 << 30}})
	require.NoError(t, e)
	p.mu.Lock()
	o := p.clients[h].ownership
	p.mu.Unlock()
	r, e := loadDomain(o)
	require.NoError(t, e)
	data, e := json.Marshal(r)
	require.NoError(t, e)
	require.NoError(t, os.WriteFile(filepath.Join(root, "ready.json"), data, 0600))
	select {}
}
func TestNativeBrokerCrash(t *testing.T) {
	if os.Getenv("OAP_DESKTOP_VM_TEST_WORKER") == "" {
		t.Skip("explicit native canary only")
	}
	root, e := os.MkdirTemp("/private/tmp", "oap-desktop-vm-broker-crash-")
	require.NoError(t, e)
	cmd := exec.Command(os.Args[0], "-test.run=^TestNativeBrokerProcess$", "-test.v")
	cmd.Env = append(os.Environ(), "OAP_DESKTOP_VM_TEST_BROKER_CHILD="+root)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	id, e := processIdentity(cmd.Process.Pid)
	require.NoError(t, e)
	waited := false
	defer func() {
		if !waited {
			if e := signalIdentity(id, syscall.SIGKILL); e != nil {
				t.Error(e)
			}
			if e := cmd.Wait(); e != nil {
				t.Log(e)
			}
		}
	}()
	var r domainRecord
	require.Eventually(t, func() bool {
		data, e := os.ReadFile(filepath.Join(root, "ready.json"))
		return e == nil && json.Unmarshal(data, &r) == nil
	}, 45*time.Second, 10*time.Millisecond)
	require.NotNil(t, r.Physical)
	t.Logf("broker=%d supervisor=%d helper=%d physical=%d domain=%s", id.PID, r.Supervisor.PID, r.Helper.PID, r.Physical.PID, r.Ownership.Directory)
	began := time.Now()
	require.NoError(t, signalIdentity(id, syscall.SIGKILL))
	require.Error(t, cmd.Wait())
	waited = true
	require.Eventually(t, func() bool { gone, e := identityAbsent(*r.Physical); return e == nil && gone }, desktopvm.StopAllowance, 10*time.Millisecond)
	t.Log("physical absence after broker SIGKILL", time.Since(began))
	p, e := New(Config{WorkerPath: os.Getenv("OAP_DESKTOP_VM_TEST_WORKER"), Image: Image{Path: "/private/image", SHA256: strings.Repeat("a", 64)}, VsockPort: 5052})
	require.NoError(t, e)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, p.Reap(ctx, r.Ownership))
	require.NoError(t, p.Cleanup(ctx, r.Ownership))
	require.NoError(t, os.Remove(filepath.Join(root, "journal-guests")))
	require.NoError(t, os.Remove(filepath.Join(root, "journal", string(r.Ownership.Handle)+".json")))
	require.NoError(t, os.Remove(filepath.Join(root, "journal", "lock")))
	require.NoError(t, os.Remove(filepath.Join(root, "journal")))
	require.NoError(t, os.Remove(filepath.Join(root, "ready.json")))
	require.NoError(t, os.Remove(root))
}
