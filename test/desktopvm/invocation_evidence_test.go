//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"k8s.io/apimachinery/pkg/util/wait"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParkedOwnerRefusesRunnableClassOrAnyFixturePod(t *testing.T) {
	for _, condition := range []string{"parked", "class-present", "runner", "pod"} {
		t.Run(condition, func(t *testing.T) {
			f := newInvocationFixture("image", "manifest")
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			objects := []client.Object{f.owner}
			switch condition {
			case "class-present":
				objects = append(objects, &api.AgentClass{ObjectMeta: metav1.ObjectMeta{Name: f.owner.Spec.Class, Namespace: "default"}})
			case "runner":
				f.owner.Status.RunnerPodName = "unexpected-runner"
			case "pod":
				objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unexpected-pod", Namespace: "default"}})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			err := checkParkedOwner(context.Background(), c, f.owner)
			if condition == "parked" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestInvocationJournalRequiresExactPrivateScopeAndHandle(t *testing.T) {
	for _, mutation := range []string{"none", "path", "policy", "owner", "installation", "handle", "public-file"} {
		t.Run(mutation, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "execution-journal")
			require.NoError(t, os.Mkdir(dir, 0700))
			handle := strings.Repeat("a", 64)
			scope := executionlease.Scope{InstallationID: "installation", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
			r := host.Record{Version: 1, Scope: scope, Ownership: host.Ownership{Handle: host.Handle(handle), Token: "synthetic-ownership-token", Directory: filepath.Join(root, "execution-journal-guests", handle)}}
			id, err := json.Marshal(struct {
				Handle host.Handle
				Scope  executionlease.Scope
			}{host.Handle(handle), scope})
			require.NoError(t, err)
			tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{UID: "call"}, Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{InstallationID: "installation", OwnerUID: "owner", AttemptID: "attempt", PolicyDigest: "policy", Sandbox: &api.SandboxHandle{Kind: "desktop-vm", Ref: base64.RawURLEncoding.EncodeToString(id)}}}}
			mode := os.FileMode(0600)
			switch mutation {
			case "path":
				r.Ownership.Directory = filepath.Join(root, "foreign")
			case "policy":
				r.Scope.PolicyDigest = "changed"
			case "owner":
				r.Scope.OwnerUID = "changed"
			case "installation":
				r.Scope.InstallationID = "changed"
			case "handle":
				tc.Status.Execution.Sandbox.Ref = "different-binding"
			case "public-file":
				mode = 0644
			}
			data, err := json.Marshal(r)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, handle+".json"), data, mode))
			got, err := readInvocationRecord(root, tc)
			if mutation == "none" {
				require.NoError(t, err)
				require.Equal(t, r.Ownership, got.Ownership)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestInvocationPollRetriesReservedJournalUntilBindingPublished(t *testing.T) {
	for _, finalBinding := range []string{"correct", "wrong"} {
		t.Run(finalBinding, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "execution-journal")
			require.NoError(t, os.Mkdir(dir, 0700))
			handle := strings.Repeat("a", 64)
			scope := executionlease.Scope{InstallationID: "installation", OwnerUID: "owner", ToolCallUID: "call", AttemptID: "attempt", PolicyDigest: "policy"}
			record := host.Record{Version: 1, Scope: scope, Ownership: host.Ownership{Handle: host.Handle(handle), Token: "synthetic", Directory: filepath.Join(root, "execution-journal-guests", handle)}, State: host.State{Phase: host.Reserved}}
			data, err := json.Marshal(record)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, handle+".json"), data, 0600))
			tc := &api.ToolCall{ObjectMeta: metav1.ObjectMeta{UID: "call"}, Status: api.ToolCallStatus{Execution: &api.InvocationExecutionStatus{InstallationID: "installation", OwnerUID: "owner", AttemptID: "attempt", PolicyDigest: "policy"}}}
			encoded, err := json.Marshal(struct {
				Handle host.Handle
				Scope  executionlease.Scope
			}{host.Handle(handle), scope})
			require.NoError(t, err)
			binding := &api.SandboxHandle{Kind: "desktop-vm", Ref: base64.RawURLEncoding.EncodeToString(encoded)}
			if finalBinding == "wrong" {
				binding.Ref = "invalid-populated-binding"
			}
			polls := 0
			err = wait.PollUntilContextTimeout(context.Background(), time.Millisecond, time.Second, true, func(context.Context) (bool, error) {
				polls++
				got, ready, pollErr := pollInvocationRecord(root, tc)
				if polls == 1 {
					require.False(t, ready)
					require.NoError(t, pollErr, "intent-only API status plus Reserved journal is a normal controller transition")
					tc.Status.Execution.Sandbox = binding
				} else if finalBinding == "correct" {
					require.True(t, ready)
					require.NoError(t, pollErr)
					require.Equal(t, record.Ownership, got.Ownership)
				}
				return ready, pollErr
			})
			require.Equal(t, 2, polls, "pending retries once; a populated mismatch must stop immediately")
			if finalBinding == "correct" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "invalid API binding")
				require.False(t, os.IsNotExist(err))
			}
		})
	}
}
