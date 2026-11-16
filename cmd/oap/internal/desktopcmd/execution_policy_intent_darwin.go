//go:build darwin && arm64

package desktopcmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"golang.org/x/sys/unix"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// This small record shares the private support directory and Bootstrap's
// exclusive installation lock. It contains no credentials or selectable API
// endpoint. An unknown UID is never cleared by absence or elapsed time: a crash
// before sending Create can therefore require explicit manual reconciliation.
type relayPolicyIntent struct {
	Version                                                                int
	Namespace, Name, Installation, AuthorityName, AuthorityUID, Nonce, UID string
}

func (e *executionHost) relayPolicyIntentPath() string {
	return filepath.Join(filepath.Dir(e.config.Directory), "execution-relay-policy.json")
}
func (e *executionHost) saveRelayPolicyIntent(p *networkingv1.NetworkPolicy) error {
	if !filepath.IsAbs(e.config.Directory) {
		return fmt.Errorf("relay policy intent requires private absolute support path")
	}
	if len(p.OwnerReferences) != 1 {
		return fmt.Errorf("invalid relay policy intent owner")
	}
	record := relayPolicyIntent{Version: 1, Namespace: p.Namespace, Name: p.Name, Installation: p.Annotations[relayInstallationAnnotation], AuthorityName: p.OwnerReferences[0].Name, AuthorityUID: string(p.OwnerReferences[0].UID), Nonce: p.Annotations[relayCreateAnnotation], UID: string(p.UID)}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if _, err = e.decodeRelayPolicyIntent(data); err != nil {
		return err
	}
	path := e.relayPolicyIntentPath()
	f, err := os.CreateTemp(filepath.Dir(path), ".execution-relay-policy-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	_, writeErr := f.Write(data)
	err = errors.Join(writeErr, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(temp, path); err != nil {
		return err
	}
	return syncRelayPolicyDirectory(filepath.Dir(path))
}
func syncRelayPolicyDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
func (e *executionHost) clearRelayPolicyIntent() error {
	if !filepath.IsAbs(e.config.Directory) {
		return fmt.Errorf("relay policy intent requires private absolute support path")
	}
	path := e.relayPolicyIntentPath()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncRelayPolicyDirectory(filepath.Dir(path))
}
func (e *executionHost) decodeRelayPolicyIntent(data []byte) (*networkingv1.NetworkPolicy, error) {
	var r relayPolicyIntent
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("trailing relay policy intent")
	}
	authority := e.trust.AuthorityKey()
	identity := regexp.MustCompile(`^[A-Za-z0-9-]{1,256}$`)
	nonce := regexp.MustCompile(`^[A-Za-z0-9-]{20,128}$`)
	if r.Version != 1 || r.Namespace != authority.Namespace || r.Name != authority.Name+"-relay" || r.Installation != e.trust.InstallationID() || r.AuthorityName != authority.Name || !identity.MatchString(r.AuthorityUID) || (r.UID != "" && !identity.MatchString(r.UID)) || (r.UID == "" && !nonce.MatchString(r.Nonce)) || (r.Nonce != "" && !nonce.MatchString(r.Nonce)) {
		return nil, fmt.Errorf("relay policy intent does not bind trusted installation")
	}
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: r.Name, Namespace: r.Namespace, UID: types.UID(r.UID), Annotations: map[string]string{relayInstallationAnnotation: r.Installation, relayCreateAnnotation: r.Nonce}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "SandboxExecutionAuthority", Name: r.AuthorityName, UID: types.UID(r.AuthorityUID)}}}}, nil
}
func (e *executionHost) loadRelayPolicyIntent() error {
	if !filepath.IsAbs(e.config.Directory) {
		return fmt.Errorf("relay policy intent requires private absolute support path")
	}
	f, err := os.OpenFile(e.relayPolicyIntentPath(), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if os.IsNotExist(err) {
		e.relayPolicy = nil
		e.relayPolicyPending = nil
		return nil
	}
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		return errors.Join(fmt.Errorf("unsafe relay policy intent file"), f.Close())
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 4097))
	if err = errors.Join(readErr, f.Close()); err != nil {
		return err
	}
	p, err := e.decodeRelayPolicyIntent(data)
	if err != nil {
		return err
	}
	if p.UID == "" {
		e.relayPolicyPending = p
		e.relayPolicy = nil
	} else {
		e.relayPolicy = p
		e.relayPolicyPending = nil
	}
	return nil
}
