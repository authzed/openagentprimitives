//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/netip"
	"reflect"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const relayCreateAnnotation = "oap.authzed.com/desktop-execution-policy-create"

const relayInstallationAnnotation = "oap.authzed.com/desktop-execution-installation"

// The address comes only from the owned persistent VM's GuestIP discovery.
// Neither a ToolCall nor an RPC can select a policy destination. Existing trust
// pins must agree with that address: DHCP changes require explicit reconciliation.
func (e *executionHost) ensureRelayPolicy(ctx context.Context) error {
	if e.relayPolicyPending != nil {
		return fmt.Errorf("execution relay policy creation unresolved; stop/reconcile before activation")
	}
	ip, err := netip.ParseAddr(e.relayIP)
	if err != nil || !ip.Is4() || !ip.IsPrivate() || ip.String() != e.relayIP {
		return fmt.Errorf("execution relay requires verified private IPv4 guest address")
	}
	if err = e.trust.Check(ctx, e.reader); err != nil {
		return err
	}
	var transport corev1.Secret
	if err = e.reader.Get(ctx, e.trust.TransportKey(), &transport); err != nil {
		return err
	}
	if string(transport.Data["endpoint"]) != "https://"+ip.String()+":5053" {
		return fmt.Errorf("verified guest address differs from pinned execution transport endpoint")
	}
	var authority api.SandboxExecutionAuthority
	if err = e.reader.Get(ctx, e.trust.AuthorityKey(), &authority); err != nil {
		return err
	}
	if authority.Namespace != cloud.WebdServiceNamespace || authority.UID == "" || authority.Spec.InstallationID != e.trust.InstallationID() {
		return fmt.Errorf("invalid execution relay policy authority")
	}
	// Recheck pins after the reads used to construct the policy so a replaced
	// authority or transport cannot be adopted between those observations.
	if err = e.trust.Check(ctx, e.reader); err != nil {
		return err
	}
	desired := e.desiredRelayPolicy(&authority, ip)
	var existing networkingv1.NetworkPolicy
	err = e.reader.Get(ctx, client.ObjectKeyFromObject(desired), &existing)
	if apierrors.IsNotFound(err) {
		// Record intent before the write. A lost response does not prove rejection.
		// The nonce identifies this exact write once its committed object is seen.
		desired.Annotations[relayCreateAnnotation] = rand.Text()
		e.relayPolicyPending = desired.DeepCopy()
		if err = e.saveRelayPolicyIntent(e.relayPolicyPending); err != nil {
			return err
		}
		if err = e.reader.Create(ctx, desired); err != nil {
			return err
		}
		if desired.UID == "" {
			return fmt.Errorf("created relay policy lacks API identity")
		}
		e.relayPolicy = desired.DeepCopy()
		if err = e.saveRelayPolicyIntent(e.relayPolicy); err != nil {
			return err
		}
		e.relayPolicyPending = nil
		return nil
	}
	if err != nil {
		return err
	}
	if existing.UID == "" || !existing.DeletionTimestamp.IsZero() || existing.Annotations[relayInstallationAnnotation] != e.trust.InstallationID() || !reflect.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) {
		return fmt.Errorf("execution relay policy conflicts with unrelated object")
	}
	if e.relayPolicy != nil && e.relayPolicy.UID != existing.UID {
		return fmt.Errorf("execution relay policy identity changed")
	}
	e.relayPolicy = existing.DeepCopy()
	if err = e.saveRelayPolicyIntent(e.relayPolicy); err != nil {
		return err
	}
	if !reflect.DeepEqual(existing.Spec, desired.Spec) {
		existing.Spec = desired.Spec
		if err = e.reader.Update(ctx, &existing); err != nil {
			return err
		}
		e.relayPolicy = existing.DeepCopy()
	}
	return nil
}

func (e *executionHost) removeRelayPolicy(ctx context.Context) error {
	if pending := e.relayPolicyPending; pending != nil {
		var observed networkingv1.NetworkPolicy
		if err := e.reader.Get(ctx, client.ObjectKeyFromObject(pending), &observed); err != nil {
			// In particular, NotFound does not fence a delayed server-side Create.
			// Retain uncertainty until this write's nonce and server UID are observed.
			return fmt.Errorf("execution relay policy create outcome unresolved: %w", err)
		}
		if observed.UID == "" || observed.Annotations[relayCreateAnnotation] != pending.Annotations[relayCreateAnnotation] || observed.Annotations[relayInstallationAnnotation] != pending.Annotations[relayInstallationAnnotation] || !reflect.DeepEqual(observed.OwnerReferences, pending.OwnerReferences) {
			return fmt.Errorf("refusing reconciliation of unrelated execution relay policy create")
		}
		e.relayPolicy = observed.DeepCopy()
		e.relayPolicyPending = nil
	}
	if e.relayPolicy == nil {
		return nil
	}
	var current networkingv1.NetworkPolicy
	err := e.reader.Get(ctx, client.ObjectKeyFromObject(e.relayPolicy), &current)
	if apierrors.IsNotFound(err) {
		if err = e.clearRelayPolicyIntent(); err != nil {
			return err
		}
		e.relayPolicy = nil
		return nil
	}
	if err != nil {
		return err
	}
	if current.UID != e.relayPolicy.UID || current.Annotations[relayInstallationAnnotation] != e.relayPolicy.Annotations[relayInstallationAnnotation] || !reflect.DeepEqual(current.OwnerReferences, e.relayPolicy.OwnerReferences) {
		return fmt.Errorf("refusing cleanup of replaced execution relay policy")
	}
	if err = e.saveRelayPolicyIntent(&current); err != nil {
		return err
	}
	uid, rv := current.UID, current.ResourceVersion
	err = e.reader.Delete(ctx, &current, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	var remaining networkingv1.NetworkPolicy
	if err = e.reader.Get(ctx, client.ObjectKeyFromObject(&current), &remaining); !apierrors.IsNotFound(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("execution relay policy deletion is not confirmed")
	}
	if err = e.clearRelayPolicyIntent(); err != nil {
		return err
	}
	e.relayPolicy = nil
	return nil
}

func (e *executionHost) desiredRelayPolicy(authority *api.SandboxExecutionAuthority, ip netip.Addr) *networkingv1.NetworkPolicy {
	protocol := corev1.ProtocolTCP
	port := intstr.FromInt32(5053)
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: authority.Name + "-relay", Namespace: authority.Namespace,
		Annotations:     map[string]string{relayInstallationAnnotation: e.trust.InstallationID()},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "SandboxExecutionAuthority", Name: authority.Name, UID: authority.UID}},
	}, Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "spicebox-operator"}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		Egress:      []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: ip.String() + "/32"}}}, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}}}},
	}}
}

// validateRelayPolicy is read-only: cleanup-only can retain exactly the known
// operator-only /32 TCP 5053 grant, but cannot create, adopt, or repair a rule.
func (e *executionHost) validateRelayPolicy(ctx context.Context) error {
	retained := e.relayPolicy
	if retained == nil || retained.UID == "" || retained.Annotations[relayCreateAnnotation] == "" || e.relayPolicyPending != nil {
		return fmt.Errorf("execution relay policy ownership unresolved")
	}
	ip, err := netip.ParseAddr(e.relayIP)
	if err != nil || !ip.Is4() || !ip.IsPrivate() || ip.String() != e.relayIP {
		return fmt.Errorf("invalid retained relay endpoint")
	}
	var transport corev1.Secret
	if err = e.reader.Get(ctx, e.trust.TransportKey(), &transport); err != nil {
		return err
	}
	if string(transport.Data["endpoint"]) != "https://"+ip.String()+":5053" {
		return fmt.Errorf("retained relay endpoint changed")
	}
	var authority api.SandboxExecutionAuthority
	if err = e.reader.Get(ctx, e.trust.AuthorityKey(), &authority); err != nil {
		return err
	}
	desired := e.desiredRelayPolicy(&authority, ip)
	var observed networkingv1.NetworkPolicy
	if err = e.reader.Get(ctx, client.ObjectKeyFromObject(retained), &observed); err != nil {
		return err
	}
	if observed.UID != retained.UID || !observed.DeletionTimestamp.IsZero() || observed.Namespace != desired.Namespace || observed.Name != desired.Name || observed.Annotations[relayInstallationAnnotation] != e.trust.InstallationID() || observed.Annotations[relayCreateAnnotation] != retained.Annotations[relayCreateAnnotation] || !reflect.DeepEqual(observed.OwnerReferences, retained.OwnerReferences) || !reflect.DeepEqual(observed.OwnerReferences, desired.OwnerReferences) || !reflect.DeepEqual(observed.Spec, desired.Spec) || !reflect.DeepEqual(observed.Spec, retained.Spec) {
		return fmt.Errorf("retained execution relay policy changed")
	}
	return e.trust.CheckPinned(ctx, e.reader)
}
