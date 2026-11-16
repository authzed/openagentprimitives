//go:build integration && desktopvm && darwin && arm64 && cgo

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/controllers/sandboxexecutionauthority"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	native "github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type nativeCredentialEvidence struct {
	DeleteError                                                                          string
	FreshSignerConfigured, FreshRuntimeConfigured                                        bool
	CachedRestoreDenial, FreshRestoreDenial                                              string
	LeaseUID                                                                             types.UID
	LeaseScope                                                                           api.ExecutionScope
	LeaseExpiry                                                                          time.Time
	LeaseGeneration                                                                      int64
	LeaseReason                                                                          string
	Kind                                                                                 string
	Secret                                                                               client.ObjectKey
	OriginalUID                                                                          types.UID
	OriginalVersion                                                                      string
	RestoredUID                                                                          types.UID
	RestoredVersion                                                                      string
	Trigger, Deleted, RenewalDenied, PhysicalAbsent, Cleanup, Restored, FenceCompleted   time.Time
	RequestToPhysicalAbsent                                                              time.Duration
	InitialEpoch, MissingEpoch, RestoredEpoch                                            int64
	MissingCredentialObserved, OriginalLeaseRevoked, AdmissionDenied, FinalizerCompleted bool
	RenewalDenial, PhysicalObservationError, StopPath                                    string
	OpensAfterRestore                                                                    int64
}

func TestNativeExecutionTransportCredentialWithdrawal(t *testing.T) {
	nativeCredentialCase(t, "transport")
}
func TestNativeExecutionSigningCredentialWithdrawal(t *testing.T) { nativeCredentialCase(t, "signing") }
func nativeCredentialCase(t *testing.T, kind string) {
	t.Helper()
	inputs, enabled, err := credentialNativePreflight(os.LookupEnv)
	require.NoError(t, err)
	if !enabled {
		t.Skip("native credential withdrawal is unconfigured; explicit complete inputs and independent source/artifact review required")
	}
	execution, err := parseHoldExecutionBundle(os.LookupEnv)
	require.NoError(t, err)
	runNativeExecutionFixture(t, inputs, execution, kind)
}

// Credential evidence uses its own trigger and names. Legacy names remain local
// to the qualified common setup and never imply a SessionHold was requested.
func nativeFixtureEvidenceJSON(e nativeHoldEvidence) ([]byte, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if e.Credential == nil {
		return json.MarshalIndent(e, "", "  ")
	}
	return credentialEvidenceJSON(data)
}

type nativeCredentialFixture struct {
	ctx            context.Context
	env            *testenv.Env
	bootstrap      *host.Bootstrap
	callController *toolcall.Reconciler
	runtime        *holdObservedRuntime
	broker         *host.Broker
	journal        string
	live           host.Record
	tc             *api.ToolCall
	req            ctrl.Request
	observed       *holdObservedProvider
	evidence       *nativeHoldEvidence
	save, retire   func()
	challenge      executionlease.RenewalRequest
}

func runNativeCredentialWithdrawal(t *testing.T, f *nativeCredentialFixture) {
	t.Helper()
	ctx := f.ctx
	c := f.env.Client
	e := f.evidence
	ce := e.Credential
	defer f.save()
	var installation api.SandboxExecutionAuthority
	require.NoError(t, c.Get(ctx, f.bootstrap.AuthorityKey(), &installation))
	require.True(t, installation.Status.Enabled)
	key, err := credentialWithdrawalKey(ce.Kind, &installation, f.bootstrap.TransportKey(), f.bootstrap.SigningKey())
	require.NoError(t, err)
	var secret corev1.Secret
	require.NoError(t, c.Get(ctx, key, &secret))
	require.NotEmpty(t, secret.UID)
	require.NotEmpty(t, secret.ResourceVersion)
	require.True(t, secret.DeletionTimestamp.IsZero())
	require.Empty(t, secret.Finalizers)
	ce.Secret = key
	ce.OriginalUID = secret.UID
	ce.OriginalVersion = secret.ResourceVersion
	ce.InitialEpoch = installation.Status.AuthorityGeneration
	// Only this in-memory copy contains material. No Secret is marshaled or printed.
	restore := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Type: secret.Type, Data: secret.DeepCopy().Data, Immutable: secret.Immutable}
	require.Equal(t, f.live.Scope, f.challenge.Scope)
	require.Equal(t, f.live.AbsoluteExpiry, f.challenge.AbsoluteExpiry)
	leaseKey := client.ObjectKey{Namespace: installation.Namespace, Name: executionlease.LeaseName(f.live.Scope)}
	var beforeLease api.SandboxExecutionLease
	require.NoError(t, c.Get(ctx, leaseKey, &beforeLease))
	require.False(t, beforeLease.Status.Revoked)
	require.Equal(t, api.ExecutionScope(f.live.Scope), beforeLease.Spec.Scope)
	require.Equal(t, f.live.AbsoluteExpiry, beforeLease.Spec.AbsoluteExpiry.Time)
	require.Equal(t, string(installation.UID), beforeLease.Status.InstallationUID)
	require.Equal(t, ce.InitialEpoch, beforeLease.Status.AuthorityGeneration)
	// Start the sampler first. Arming sends the monotonic origin; the goroutine
	// performs no RPC, diagnostic IO, native control operation or shared lock.
	armed := make(chan time.Time, 1)
	physical := make(chan credentialPhysicalObservation, 1)
	go func() {
		origin, ok := <-armed
		if !ok {
			return
		}
		physical <- credentialPhysicalSample(ctx, origin, 15*time.Second, func() (bool, error) { return native.AcceptanceProcessAbsent(e.Birth.Physical) })
	}()

	// Do not insert saving, diagnostics, waits or control calls between origin and
	// guarded mutation. UID+RV prevent deleting a replacement or changed Secret.
	origin := time.Now()
	// The lease/credential API reads above may have consumed the earlier budget.
	// Reject at the actual trigger boundary so natural expiry cannot qualify stop.
	if budgetErr := credentialOriginalBudget(f.live.AbsoluteExpiry, origin, 30*time.Second); budgetErr != nil {
		close(armed)
		require.NoError(t, budgetErr)
	}
	e.RemainingOriginalAbsolute = f.live.AbsoluteExpiry.Sub(origin)
	ce.Trigger = origin
	armed <- origin
	deleteErr := c.Delete(ctx, &secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
	// Always drain the independent sampler before any fatal assertion after trigger.
	defer func() {
		if ce.PhysicalAbsent.IsZero() && ce.PhysicalObservationError == "" {
			result := <-physical
			ce.PhysicalAbsent = result.at
			ce.RequestToPhysicalAbsent = result.elapsed
			if result.err != nil {
				ce.PhysicalObservationError = holdDiagnostic(result.err.Error())
			}
		}
	}()
	if deleteErr != nil {
		ce.DeleteError = holdDiagnostic(deleteErr.Error())
	}
	require.NoError(t, deleteErr)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Secret{})), "exact owned credential must actually be missing")
	ce.Deleted = time.Now()
	ce.MissingCredentialObserved = true
	// The genuine pretrigger challenge uses the retained real cached signer and
	// issuance controller. No replacement signer or manually disconnected stream.
	_, renewErr := f.callController.RenewExecutionLease(ctx, f.req.NamespacedName, f.challenge)
	require.Error(t, renewErr)
	ce.RenewalDenied = time.Now()
	ce.RenewalDenial = holdDiagnostic(renewErr.Error())
	require.NoError(t, credentialOriginalBudget(f.live.AbsoluteExpiry, ce.RenewalDenied, 0))
	controller := &sandboxexecutionauthority.Reconciler{Client: c, Reader: c, Installation: f.bootstrap.AuthorityKey()}
	holdPoll(t, ctx, 5*time.Second, func() (bool, error) {
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: f.bootstrap.AuthorityKey()})
		if apierrors.IsConflict(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	})
	require.NoError(t, c.Get(ctx, f.bootstrap.AuthorityKey(), &installation))
	ce.MissingEpoch = installation.Status.AuthorityGeneration
	var lease api.SandboxExecutionLease
	require.NoError(t, c.Get(ctx, leaseKey, &lease))
	ce.OriginalLeaseRevoked = lease.Status.Revoked
	ce.LeaseUID = lease.UID
	ce.LeaseScope = lease.Spec.Scope
	ce.LeaseExpiry = lease.Spec.AbsoluteExpiry.Time
	ce.LeaseGeneration = lease.Status.AuthorityGeneration
	ce.LeaseReason = holdDiagnostic(lease.Status.Reason)
	require.NoError(t, credentialOriginalBudget(f.live.AbsoluteExpiry, time.Now(), 0))
	require.NoError(t, credentialWithdrawalAuthorityEvidence(ce.Kind, &installation, &lease, f.live.Scope, f.live.AbsoluteExpiry, ce.InitialEpoch, renewErr))
	require.Equal(t, beforeLease.UID, lease.UID)
	require.Equal(t, string(installation.UID), lease.Status.InstallationUID)
	result := <-physical
	ce.PhysicalAbsent = result.at
	ce.RequestToPhysicalAbsent = result.elapsed
	if result.err != nil {
		ce.PhysicalObservationError = holdDiagnostic(result.err.Error())
	}
	require.NoError(t, result.err)
	require.LessOrEqual(t, result.elapsed, 15*time.Second)
	require.False(t, result.at.IsZero())
	// Keep production reconcile and live bridge running until host-confirmed
	// cleanup. Trusted cleanup does not require the deleted execution credential.
	holdPoll(t, ctx, 30*time.Second, func() (bool, error) {
		if err := c.Get(ctx, f.req.NamespacedName, f.tc); err != nil {
			return false, err
		}
		return f.tc.Status.Execution != nil && f.tc.Status.Execution.CleanupCompletedAt != nil, nil
	})
	ce.Cleanup = time.Now()
	f.retire()
	require.NotNil(t, f.tc.Status.Execution.StopRequestedAt)
	require.NotNil(t, f.tc.Status.Execution.TerminatedAt)
	require.Equal(t, "complete", f.tc.Status.Execution.CleanupState)
	require.Equal(t, "acknowledged", f.tc.Status.Execution.RevocationState)
	for _, typ := range []string{api.ToolCallConditionExecutionRevoked, api.ToolCallConditionExecutionTerminated, api.ToolCallConditionExecutionCleanupComplete} {
		condition := apimeta.FindStatusCondition(f.tc.Status.Conditions, typ)
		require.NotNil(t, condition)
		require.Equal(t, metav1.ConditionTrue, condition.Status)
		require.Equal(t, "HostConfirmed", condition.Reason)
	}
	require.False(t, f.tc.Status.Execution.CleanupCompletedAt.Before(f.tc.Status.Execution.TerminatedAt))
	_, err = os.Lstat(f.live.Ownership.Directory)
	e.GuestStorageAbsentObserved = os.IsNotExist(err)
	require.True(t, e.GuestStorageAbsentObserved, "owned storage must be absent")
	for _, birth := range []native.ProcessIdentity{e.Birth.Helper, e.Birth.Supervisor, e.Birth.Physical} {
		absent, err := native.AcceptanceProcessAbsent(birth)
		require.NoError(t, err)
		require.True(t, absent)
	}
	e.AllActorBirthsAbsentObserved = true
	calls, overflow := f.runtime.observations()
	require.False(t, overflow)
	ce.StopPath = "lease expiry fallback possible; no delivered runtime revoke observed"
	for _, call := range calls {
		if call.Error == "" && !call.After.Before(origin) {
			ce.StopPath = "production runtime revoke delivered; lease expiry fallback also armed"
			break
		}
	}
	// Fresh work is admitted only through the production controller. While the
	// Secret is absent the admission denial must precede any new host reservation.
	fresh := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{Name: "native-credential-missing-admission", Namespace: f.tc.Namespace, OwnerReferences: f.tc.OwnerReferences}, Spec: *f.tc.Spec.DeepCopy()}
	require.NoError(t, c.Create(ctx, fresh))
	holdPoll(t, ctx, 5*time.Second, func() (bool, error) {
		_, err := f.callController.Reconcile(ctx, holdRequest(fresh))
		if err != nil {
			return false, err
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(fresh), fresh); err != nil {
			return false, err
		}
		condition := apimeta.FindStatusCondition(fresh.Status.Conditions, api.ToolCallConditionFailed)
		if condition == nil || condition.Status != metav1.ConditionTrue {
			return false, nil
		}
		if condition.Reason != api.ReasonSandboxUnresolved || !strings.Contains(condition.Message, "installation disabled") {
			return false, fmt.Errorf("fresh work was denied for unrelated reason")
		}
		return true, nil
	})
	require.True(t, fresh.Status.Execution == nil || fresh.Status.Execution.Sandbox == nil)
	ce.AdmissionDenied = true
	require.EqualValues(t, 1, f.observed.opens.Load())
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Secret{})))
	frozen := f.tc.Status.Execution.DeepCopy()
	require.NoError(t, c.Create(ctx, restore))
	require.NotEmpty(t, restore.UID)
	require.NotEqual(t, ce.OriginalUID, restore.UID)
	ce.Restored = time.Now()
	ce.RestoredUID = restore.UID
	ce.RestoredVersion = restore.ResourceVersion
	var restored corev1.Secret
	require.NoError(t, c.Get(ctx, key, &restored))
	require.True(t, reflect.DeepEqual(secret.Data, restored.Data), "restored credential must preserve original synthetic bytes")
	holdPoll(t, ctx, 5*time.Second, func() (bool, error) {
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: f.bootstrap.AuthorityKey()})
		if apierrors.IsConflict(err) {
			return false, nil
		}
		return err == nil, err
	})
	require.NoError(t, c.Get(ctx, f.bootstrap.AuthorityKey(), &installation))
	require.True(t, installation.Status.Enabled)
	require.Greater(t, installation.Status.AuthorityGeneration, ce.MissingEpoch)
	ce.RestoredEpoch = installation.Status.AuthorityGeneration
	if ce.Kind == "transport" {
		require.Equal(t, string(restore.UID), installation.Status.CredentialUID)
	} else {
		require.Equal(t, string(restore.UID), installation.Status.SigningCredentialUID)
	}
	// Reload through the production constructors to prove durable old-attempt
	// fencing with valid restored credentials, beyond a cached signer's UID check.
	freshAuthority, freshSigner, err := executionAuthorityConfig(ctx, c)
	require.NoError(t, err)
	require.Equal(t, f.bootstrap.AuthorityKey(), freshAuthority)
	require.NotNil(t, freshSigner)
	ce.FreshSignerConfigured = true
	factories, err := desktopExecutionFactories(ctx, c)
	require.NoError(t, err)
	factory, ok := factories["desktop-vm"]
	require.True(t, ok)
	freshRuntime, err := factory(sandboxkinds.Deps{})
	require.NoError(t, err)
	require.NotNil(t, freshRuntime)
	ce.FreshRuntimeConfigured = true
	restarted := *f.callController
	restarted.ExecutionSigner = freshSigner
	restarted.Runtimes = sandboxkinds.Runtimes{"desktop-vm": freshRuntime}
	_, cachedErr := f.callController.RenewExecutionLease(ctx, f.req.NamespacedName, f.challenge)
	require.Error(t, cachedErr)
	ce.CachedRestoreDenial = holdDiagnostic(cachedErr.Error())
	for i := 0; i < 15; i++ {
		_, err := restarted.Reconcile(ctx, f.req)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, f.req.NamespacedName, f.tc))
		require.Equal(t, frozen.AttemptID, f.tc.Status.Execution.AttemptID)
		require.Equal(t, frozen.AbsoluteDeadline, f.tc.Status.Execution.AbsoluteDeadline)
		require.Equal(t, frozen.Sandbox, f.tc.Status.Execution.Sandbox)
		require.Equal(t, "acknowledged", f.tc.Status.Execution.RevocationState)
		require.EqualValues(t, 1, f.observed.opens.Load())
		for _, birth := range []native.ProcessIdentity{e.Birth.Helper, e.Birth.Supervisor, e.Birth.Physical} {
			absent, err := native.AcceptanceProcessAbsent(birth)
			require.NoError(t, err)
			require.True(t, absent)
		}
		_, statErr := os.Lstat(f.live.Ownership.Directory)
		require.True(t, os.IsNotExist(statErr), "owned storage must remain absent")
		_, err = restarted.RenewExecutionLease(ctx, f.req.NamespacedName, f.challenge)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "execution revoked") || strings.Contains(err.Error(), "execution attempt ended or revoked") || strings.Contains(err.Error(), "invocation installation identity changed"), "restored fresh issuer must deny permanent original fencing")
		ce.FreshRestoreDenial = holdDiagnostic(err.Error())
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Second):
		}
	}
	ce.FenceCompleted = time.Now()
	ce.OpensAfterRestore = f.observed.opens.Load()
	require.NoError(t, c.Get(ctx, leaseKey, &lease))
	require.True(t, lease.Status.Revoked)
	require.Equal(t, beforeLease.Spec, lease.Spec)
	require.Equal(t, beforeLease.UID, lease.UID)
	var pods corev1.PodList
	require.NoError(t, c.List(ctx, &pods, client.InNamespace("default")))
	require.Empty(t, pods.Items)
	require.Contains(t, f.tc.Finalizers, api.FinalizerToolCall)
	require.NoError(t, c.Delete(ctx, f.tc))
	holdPoll(t, ctx, 10*time.Second, func() (bool, error) {
		_, err := restarted.Reconcile(ctx, f.req)
		if err != nil {
			return false, err
		}
		err = c.Get(ctx, f.req.NamespacedName, &api.ToolCall{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	ce.FinalizerCompleted = true
	f.save()
}
