package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestNativeCredentialPreflight(t *testing.T) {
	complete := holdConfiguredEnv()
	delete(complete, "OAP_NATIVE_SESSIONHOLD")
	complete["OAP_NATIVE_CREDENTIAL_WITHDRAWAL"] = "1"
	for _, key := range []string{"EXECUTION_DIR", "WORKER_SHA256", "IMAGE_SHA256", "CATALOG_SHA256"} {
		complete["OAP_NATIVE_SESSIONHOLD_"+key] = strings.Repeat("a", 64)
	}
	complete["OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR"] = "/private/tmp/reviewed/execution"
	for _, tc := range []struct {
		name          string
		values        map[string]string
		enabled, fail bool
	}{
		{"unconfigured", nil, false, false},
		{"valid peer", holdConfiguredEnv(), false, false},
		{"shared intent lacks opt in", map[string]string{"OAP_SESSIONHOLD_SPICEDB": "/private/tmp/spicedb"}, false, true},
		{"empty own flag", map[string]string{"OAP_NATIVE_CREDENTIAL_WITHDRAWAL": ""}, false, true},
		{"malformed own flag", map[string]string{"OAP_NATIVE_CREDENTIAL_WITHDRAWAL": "true"}, false, true},
		{"complete", complete, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, enabled, err := credentialNativePreflight(holdPreflightEnv(tc.values))
			require.Equal(t, tc.enabled, enabled)
			require.Equal(t, tc.fail, err != nil)
		})
	}
	for _, key := range []string{"OAP_SESSIONHOLD_SPICEDB", "OAP_SESSIONHOLD_SPICEDB_SHA256", "OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", "OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", "OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256", "KUBEBUILDER_ASSETS"} {
		t.Run("missing "+key, func(t *testing.T) {
			values := map[string]string{}
			for k, v := range complete {
				values[k] = v
			}
			delete(values, key)
			_, enabled, err := credentialNativePreflight(holdPreflightEnv(values))
			require.Error(t, err)
			require.False(t, enabled)
		})
	}
	for _, key := range []string{"USE_EXISTING_CLUSTER", "TEST_ASSET_KUBE_APISERVER", "TEST_ASSET_ETCD", "TEST_ASSET_KUBECTL"} {
		t.Run("ambient "+key, func(t *testing.T) {
			values := map[string]string{}
			for k, v := range complete {
				values[k] = v
			}
			if key == "USE_EXISTING_CLUSTER" {
				values[key] = "true"
			} else {
				values[key] = ""
			}
			_, enabled, err := credentialNativePreflight(holdPreflightEnv(values))
			require.ErrorContains(t, err, key)
			require.False(t, enabled)
		})
	}
	for _, tc := range []struct{ key, value string }{
		{"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "relative"},
		{"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "/private/tmp/../other"},
		{"OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", ""},
		{"OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", strings.Repeat("A", 64)},
		{"OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256", "abcd"},
	} {
		t.Run("malformed "+tc.key+tc.value, func(t *testing.T) {
			values := map[string]string{}
			for k, v := range complete {
				values[k] = v
			}
			values[tc.key] = tc.value
			_, enabled, err := credentialNativePreflight(holdPreflightEnv(values))
			require.Error(t, err)
			require.False(t, enabled)
			// Explicit malformed shared intent is an error even when addressed to a peer.
			delete(values, "OAP_NATIVE_CREDENTIAL_WITHDRAWAL")
			values["OAP_NATIVE_SESSIONHOLD"] = "1"
			_, enabled, err = credentialNativePreflight(holdPreflightEnv(values))
			require.Error(t, err)
			require.False(t, enabled)
		})
	}
	peer := holdConfiguredEnv()
	peer["OAP_NATIVE_SESSIONHOLD_WORKER_SHA256"] = ""
	_, enabled, err := credentialNativePreflight(holdPreflightEnv(peer))
	require.Error(t, err)
	require.False(t, enabled)

}

func TestNativeCredentialReferenceBinding(t *testing.T) {
	a := &api.SandboxExecutionAuthority{}
	a.Namespace = "owned"
	a.Spec.TransportSecretName = "transport"
	a.Spec.SigningSecretName = "signing"
	transport := client.ObjectKey{Namespace: "owned", Name: "transport"}
	signing := client.ObjectKey{Namespace: "owned", Name: "signing"}
	for _, kind := range []string{"transport", "signing"} {
		key, err := credentialWithdrawalKey(kind, a, transport, signing)
		require.NoError(t, err)
		require.Equal(t, kind, key.Name)
	}
	for _, tc := range []struct {
		kind               string
		transport, signing client.ObjectKey
	}{
		{"unknown", transport, signing}, {"transport", signing, signing}, {"signing", transport, transport}, {"transport", client.ObjectKey{Namespace: "ambient", Name: "transport"}, signing},
	} {
		_, err := credentialWithdrawalKey(tc.kind, a, tc.transport, tc.signing)
		require.Error(t, err)
	}
}

// Dedicated input never opts a peer test in by changing process environment.
func credentialNativePreflight(lookup func(string) (string, bool)) (holdNativeInputs, bool, error) {
	opt, present := lookup("OAP_NATIVE_CREDENTIAL_WITHDRAWAL")
	if !present {
		// A fully validated legacy request belongs to the peer test.
		inputs, enabled, err := holdNativePreflight(lookup)
		if err != nil {
			return holdNativeInputs{}, false, err
		}
		if enabled {
			anyBundle := false
			for _, key := range credentialBundleKeys {
				if _, present := lookup(key); present {
					anyBundle = true
				}
			}
			if anyBundle {
				if err := credentialBundlePreflight(lookup); err != nil {
					return holdNativeInputs{}, false, err
				}
			}
			return inputs, false, nil
		}
		return inputs, false, nil
	}
	reject := func(message string) (holdNativeInputs, bool, error) {
		return holdNativeInputs{}, false, fmt.Errorf("native credential withdrawal preflight: %s", message)
	}
	if opt != "1" {
		return reject("OAP_NATIVE_CREDENTIAL_WITHDRAWAL must be explicitly 1")
	}
	adapter := func(key string) (string, bool) {
		if key == "OAP_NATIVE_SESSIONHOLD" {
			return "1", true
		}
		return lookup(key)
	}
	inputs, enabled, err := holdNativePreflight(adapter)
	if err != nil || !enabled {
		return inputs, false, err
	}
	if err := credentialBundlePreflight(lookup); err != nil {
		return holdNativeInputs{}, false, err
	}

	return inputs, true, nil
}

var credentialBundleKeys = []string{"OAP_NATIVE_SESSIONHOLD_EXECUTION_DIR", "OAP_NATIVE_SESSIONHOLD_WORKER_SHA256", "OAP_NATIVE_SESSIONHOLD_IMAGE_SHA256", "OAP_NATIVE_SESSIONHOLD_CATALOG_SHA256"}

func credentialBundlePreflight(lookup func(string) (string, bool)) error {
	for _, key := range credentialBundleKeys {
		value, ok := lookup(key)
		if !ok {
			return fmt.Errorf("%s requires complete explicit bundle pins", key)
		}
		if key == credentialBundleKeys[0] {
			if !filepath.IsAbs(value) || filepath.Clean(value) != value {
				return fmt.Errorf("%s requires absolute clean directory", key)
			}
		} else {
			decoded, err := hex.DecodeString(value)
			if err != nil || len(decoded) != 32 || strings.ToLower(value) != value {
				return fmt.Errorf("%s requires lowercase SHA256", key)
			}
		}
	}
	return nil
}

func credentialWithdrawalKey(kind string, a *api.SandboxExecutionAuthority, transport, signing client.ObjectKey) (client.ObjectKey, error) {
	if a == nil {
		return client.ObjectKey{}, fmt.Errorf("missing owned installation")
	}
	var selected client.ObjectKey
	var name string
	switch kind {
	case "transport":
		selected = transport
		name = a.Spec.TransportSecretName
	case "signing":
		selected = signing
		name = a.Spec.SigningSecretName
	default:
		return selected, fmt.Errorf("unknown credential kind")
	}
	if name == "" || selected.Namespace != a.Namespace || selected.Name != name {
		return client.ObjectKey{}, fmt.Errorf("credential does not match owned installation reference")
	}
	return selected, nil
}

func TestNativeCredentialAuthorityEvidenceRejectsUnrelatedDenials(t *testing.T) {
	scope := executionlease.Scope{InstallationID: "install", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
	expiry := time.Unix(1000, 0)
	a := &api.SandboxExecutionAuthority{}
	a.Status.AuthorityGeneration = 3
	l := &api.SandboxExecutionLease{}
	l.Spec.Scope = api.ExecutionScope(scope)
	l.Spec.AbsoluteExpiry.Time = expiry
	l.Status.Revoked = true
	l.Status.Reason = "installation execution authority changed"
	for _, message := range []string{"installation execution disabled", "invocation installation identity changed", "execution attempt ended or revoked"} {
		require.NoError(t, credentialWithdrawalAuthorityEvidence("transport", a, l, scope, expiry, 2, errors.New(message)))
	}
	for _, message := range []string{"execution expired", "Desktop bridge refused request (403)", "immutable execution identity mismatch", ""} {
		require.Error(t, credentialWithdrawalAuthorityEvidence("transport", a, l, scope, expiry, 2, errors.New(message)))
	}
	require.Error(t, credentialWithdrawalAuthorityEvidence("transport", a, l, scope, expiry, 2, nil))
	a.Status.Enabled = true
	require.Error(t, credentialWithdrawalAuthorityEvidence("transport", a, l, scope, expiry, 2, errors.New("installation execution disabled")))
	a.Status.Enabled = false
	l.Spec.Scope.AttemptID = "other"
	require.Error(t, credentialWithdrawalAuthorityEvidence("transport", a, l, scope, expiry, 2, errors.New("installation execution disabled")))
	l.Spec.Scope = api.ExecutionScope(scope)
	l.Status.Reason = "SessionHold"
	require.Error(t, credentialWithdrawalAuthorityEvidence("transport", a, l, scope, expiry, 2, errors.New("execution attempt ended or revoked")))
}
func TestNativeCredentialEvidencePreservesFailureWithoutHoldClaims(t *testing.T) {
	got, err := credentialEvidenceJSON([]byte(`{"Root":"owned","PreholdAt":"observed","PreholdError":"qualification failed","BirthObserved":true,"HoldRequest":"zero","Released":"zero","RequestToPhysicalAbsent":0,"Credential":{"Kind":"signing","PhysicalObservationError":"unknown"}}`))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(got, &fields))
	require.JSONEq(t, `"qualification failed"`, string(fields["PretriggerError"]))
	require.JSONEq(t, `true`, string(fields["BirthObserved"]))
	require.NotContains(t, fields, "HoldRequest")
	require.NotContains(t, fields, "Released")
	require.NotContains(t, fields, "PreholdAt")
	require.Contains(t, fields, "Credential")
	require.Contains(t, fields, "PretriggerAt")
}
func credentialWithdrawalAuthorityEvidence(kind string, a *api.SandboxExecutionAuthority, l *api.SandboxExecutionLease, scope executionlease.Scope, expiry time.Time, initial int64, denial error) error {
	if a == nil || l == nil || a.Status.Enabled || a.Status.AuthorityGeneration <= initial {
		return fmt.Errorf("missing disabled changed installation epoch")
	}
	switch kind {
	case "transport":
		if a.Status.CredentialUID != "" {
			return fmt.Errorf("transport credential still observed")
		}
	case "signing":
		if a.Status.SigningCredentialUID != "" {
			return fmt.Errorf("signing credential still observed")
		}
	default:
		return fmt.Errorf("unknown credential kind")
	}
	if l.Spec.Scope != api.ExecutionScope(scope) || !l.Spec.AbsoluteExpiry.Time.Equal(expiry) || !l.Status.Revoked || !strings.Contains(l.Status.Reason, "installation") || !strings.Contains(l.Status.Reason, "authority changed") {
		return fmt.Errorf("original attempt lacks durable installation revocation")
	}
	if denial == nil {
		return fmt.Errorf("fresh issuer did not deny")
	}
	message := denial.Error()
	for _, accepted := range []string{"installation execution disabled", "invocation installation identity changed", "execution attempt ended or revoked", "execution revoked: installation"} {
		if strings.Contains(message, accepted) {
			return nil
		}
	}
	return fmt.Errorf("issuer denial unrelated to withdrawn authority")
}

func credentialEvidenceJSON(data []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for old, newName := range map[string]string{"PreholdAt": "PretriggerAt", "PreholdState": "PretriggerState", "PreholdError": "PretriggerError", "OpensBeforeHold": "OpensBeforeWithdrawal"} {
		if value, ok := fields[old]; ok {
			fields[newName] = value
			delete(fields, old)
		}
	}
	for _, key := range []string{"HoldRequest", "HoldCreated", "HoldObserved", "RenewalDenied", "RevocationObserved", "PhysicalAbsent", "CleanupObserved", "Released", "WitnessObserved", "RequestToPhysicalAbsent", "RequestToRevocation", "OpensAfterRelease", "SnapshotContainment", "RenewalDenialReason", "PostHoldChallengeDenial", "GuardStopReason", "HoldCreateElapsed", "HoldObservationElapsed", "RenewalDenialElapsed", "CleanupElapsed", "DeliveredRevocationAt", "DeliveredRevocationElapsed"} {
		delete(fields, key)
	}
	return json.MarshalIndent(fields, "", "  ")
}

type credentialPhysicalObservation struct {
	at      time.Time
	elapsed time.Duration
	err     error
}

func credentialPhysicalSample(ctx context.Context, origin time.Time, bound time.Duration, observe func() (bool, error)) credentialPhysicalObservation {
	remaining := time.Until(origin.Add(bound))
	if remaining <= 0 {
		return credentialPhysicalObservation{err: fmt.Errorf("physical birth observation missed original stop deadline")}
	}
	deadline := time.NewTimer(remaining)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		absent, err := observe()
		if err != nil {
			return credentialPhysicalObservation{err: err}
		}
		if absent {
			now := time.Now()
			result := credentialPhysicalObservation{at: now, elapsed: now.Sub(origin)}
			if result.elapsed > bound {
				result.err = fmt.Errorf("physical birth absent after original stop deadline")
			}
			return result
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return credentialPhysicalObservation{err: fmt.Errorf("physical birth remained at original stop deadline")}
		case <-ctx.Done():
			return credentialPhysicalObservation{err: ctx.Err()}
		}
	}
}
func TestNativeCredentialPhysicalSamplingKeepsTriggerOrigin(t *testing.T) {
	origin := time.Now().Add(-25 * time.Millisecond)
	result := credentialPhysicalSample(context.Background(), origin, time.Second, func() (bool, error) { return true, nil })
	require.NoError(t, result.err)
	require.False(t, result.at.IsZero())
	require.GreaterOrEqual(t, result.elapsed, 25*time.Millisecond)
}
func TestNativeCredentialPhysicalSamplingPreservesUnknownAndDeadline(t *testing.T) {
	unknown := errors.New("birth observation unavailable")
	result := credentialPhysicalSample(context.Background(), time.Now(), time.Second, func() (bool, error) { return false, unknown })
	require.ErrorIs(t, result.err, unknown)
	require.True(t, result.at.IsZero())
	result = credentialPhysicalSample(context.Background(), time.Now().Add(-2*time.Second), time.Second, func() (bool, error) { t.Fatal("expired measurement cannot get a fresh window"); return true, nil })
	require.Error(t, result.err)
	require.True(t, result.at.IsZero())
}

// Evaluate the immutable original expiry at the consuming event, rather than
// retaining a budget witness from before a potentially slow authoritative read.
func credentialOriginalBudget(expiry, observed time.Time, minimum time.Duration) error {
	if expiry.Sub(observed) <= minimum {
		return fmt.Errorf("original execution budget no longer qualifies credential evidence")
	}
	return nil
}
func TestNativeCredentialOriginalBudgetRejectsStalePrereadQualification(t *testing.T) {
	beforeRead := time.Unix(1000, 0)
	originalExpiry := beforeRead.Add(31 * time.Second)
	require.NoError(t, credentialOriginalBudget(originalExpiry, beforeRead, 30*time.Second))
	afterRead := beforeRead.Add(25 * time.Second)
	require.Error(t, credentialOriginalBudget(originalExpiry, afterRead, 30*time.Second), "six seconds after the final API read cannot qualify withdrawal")
	require.Error(t, credentialOriginalBudget(originalExpiry, beforeRead.Add(time.Second), 30*time.Second), "exactly thirty seconds is insufficient")
}
func TestNativeCredentialOriginalBudgetRejectsExpiryAtEvidence(t *testing.T) {
	originalExpiry := time.Unix(1031, 0)
	require.NoError(t, credentialOriginalBudget(originalExpiry, originalExpiry.Add(-time.Nanosecond), 0))
	require.Error(t, credentialOriginalBudget(originalExpiry, originalExpiry, 0), "expired renewal evidence cannot qualify")
	require.Error(t, credentialOriginalBudget(originalExpiry, originalExpiry.Add(time.Nanosecond), 0), "expired authority evidence cannot qualify")
}
