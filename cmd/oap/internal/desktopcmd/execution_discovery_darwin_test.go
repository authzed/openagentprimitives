//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type executionDiscoveryTransport func(*http.Request) (*http.Response, error)

func (f executionDiscoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func executionDiscoveryReply(t *testing.T, code int, value any) *http.Response {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(data)))}
}
func executionDiscoveryLists() map[string]metav1.APIResourceList {
	return map[string]metav1.APIResourceList{
		"/api/v1": {GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "secrets", SingularName: "secret", Namespaced: true, Kind: "Secret"}}},
		"/apis/agentprimitives.authzed.com/v1alpha1": {GroupVersion: "agentprimitives.authzed.com/v1alpha1", APIResources: []metav1.APIResource{{Name: "sandboxexecutionauthorities", SingularName: "sandboxexecutionauthority", Namespaced: true, Kind: "SandboxExecutionAuthority"}}},
		"/apis/apps/v1":              {GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", SingularName: "deployment", Namespaced: true, Kind: "Deployment"}}},
		"/apis/networking.k8s.io/v1": {GroupVersion: "networking.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "networkpolicies", SingularName: "networkpolicy", Namespaced: true, Kind: "NetworkPolicy"}}},
	}
}
func executionDiscoveryBundle(t *testing.T, transport http.RoundTripper) *kube.Bundle {
	t.Helper()
	return &kube.Bundle{REST: &rest.Config{Host: "https://execution.invalid", Transport: transport, QPS: 50, Burst: 100}, Controller: fake.NewClientBuilder().WithScheme(kube.Scheme).Build()}
}

// Retry discovery before provisioning; the returned real data client must never
// lazily rediscover while creating/reading trust and must outlive startup context.
func TestExecutionDiscoveryReadinessRetriesAndReusesMapper(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lists := executionDiscoveryLists()
		discoveryReads, dataReads, writes := 0, 0, 0
		bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
			if list, ok := lists[r.URL.Path]; ok {
				require.Equal(t, http.MethodGet, r.Method)
				discoveryReads++
				deadline, ok := r.Context().Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 2*time.Second)
				if discoveryReads == 1 {
					return executionDiscoveryReply(t, 503, &metav1.Status{Status: "Failure", Reason: metav1.StatusReasonServiceUnavailable, Code: 503}), nil
				}
				return executionDiscoveryReply(t, 200, list), nil
			}
			if r.Method != http.MethodGet {
				writes++
				return nil, errors.New("unexpected write")
			}
			require.Equal(t, "/api/v1/namespaces/default/secrets/probe", r.URL.Path)
			_, hasDeadline := r.Context().Deadline()
			require.False(t, hasDeadline, "startup/discovery timeout must not escape into the data client")
			dataReads++
			return executionDiscoveryReply(t, 200, &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: "default"}}), nil
		}))
		started := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		ready, err := executionStartupClient(ctx, bundle, false)
		require.NoError(t, err)
		cancel()
		require.Equal(t, time.Second, time.Since(started))
		require.Equal(t, 5, discoveryReads)
		require.Zero(t, writes)
		require.Zero(t, bundle.REST.Timeout, "only a discovery config copy may receive a short timeout")
		time.Sleep(time.Minute)
		require.NoError(t, ready.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "probe"}, &corev1.Secret{}))
		require.Equal(t, 1, dataReads)
		require.Equal(t, 5, discoveryReads)
	})
}

func TestExecutionDiscoveryReadinessBudgetAndCancellation(t *testing.T) {
	for _, mode := range []string{"budget", "caller deadline", "already cancelled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					<-r.Context().Done()
					return nil, r.Context().Err()
				}))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				want := context.DeadlineExceeded
				if mode == "caller deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 750*time.Millisecond)
					defer stop()
				}
				if mode == "already cancelled" {
					cancel()
					want = context.Canceled
				}
				started := time.Now()
				ready, err := executionStartupClient(ctx, bundle, false)
				require.Nil(t, ready)
				require.ErrorIs(t, err, want)
				require.LessOrEqual(t, time.Since(started), 45*time.Second)
				if mode == "budget" {
					require.Equal(t, 45*time.Second, time.Since(started))
					require.Greater(t, calls, 1)
				}
				if mode == "caller deadline" {
					require.Equal(t, 1, calls)
				}
				if mode == "already cancelled" {
					require.Zero(t, calls)
				}
			})
		})
	}
}

func TestExecutionDiscoveryReadinessHardFailuresBeforeTrustIntent(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls, writes := 0, 0
			bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet {
					writes++
				}
				return executionDiscoveryReply(t, status, &metav1.Status{Status: "Failure", Reason: metav1.StatusReason(http.StatusText(status)), Code: int32(status)}), nil
			}))
			trust, err := host.OpenBootstrap(t.TempDir() + "/trust")
			require.NoError(t, err)
			defer trust.Close()
			_, err = executionStartupClient(context.Background(), bundle, trust.Initialized())
			require.Error(t, err)
			require.Equal(t, 1, calls)
			require.Zero(t, writes)
			require.False(t, trust.Initialized(), "readiness failure must precede new trust intent")
		})
	}
}

func TestExecutionDiscoveryReadinessRejectsWrongMappings(t *testing.T) {
	for _, mode := range []string{"wrong plural", "cluster scoped", "wrong group version"} {
		t.Run(mode, func(t *testing.T) {
			lists := executionDiscoveryLists()
			list := lists["/api/v1"]
			switch mode {
			case "wrong plural":
				list.APIResources[0].Name = "wrongsecrets"
			case "cluster scoped":
				list.APIResources[0].Namespaced = false
			case "wrong group version":
				list.GroupVersion = "apps/v1"
			}
			lists["/api/v1"] = list
			calls := 0
			bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return executionDiscoveryReply(t, 200, lists[r.URL.Path]), nil
			}))
			ready, err := executionStartupClient(context.Background(), bundle, false)
			require.Nil(t, ready)
			require.Error(t, err)
			require.LessOrEqual(t, calls, 4, "invalid mapping is not a retryable readiness gap")
		})
	}
}

func TestExecutionDiscoveryReadinessMissingKindAnd429Recover(t *testing.T) {
	for _, mode := range []string{"missing kind", "429"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lists := executionDiscoveryLists()
				first := true
				bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
					list := lists[r.URL.Path]
					if first {
						first = false
						if mode == "429" {
							response := executionDiscoveryReply(t, 429, &metav1.Status{Status: "Failure", Reason: metav1.StatusReasonTooManyRequests, Code: 429})
							response.Header.Set("Retry-After", "300")
							return response, nil
						}
						list.APIResources = nil
					}
					return executionDiscoveryReply(t, 200, list), nil
				}))
				started := time.Now()
				ready, err := executionStartupClient(context.Background(), bundle, false)
				require.NoError(t, err)
				require.NotNil(t, ready)
				require.Equal(t, time.Second, time.Since(started), "no client-go Retry-After sleep may escape the outer startup loop")
			})
		})
	}
}

func TestExecutionDiscoveryReadinessInitializedBypassesDiscovery(t *testing.T) {
	calls := 0
	bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("must not rediscover") }))
	ready, err := executionStartupClient(context.Background(), bundle, true)
	require.NoError(t, err)
	require.Same(t, bundle.Controller, ready)
	require.Zero(t, calls)
}

func TestExecutionDiscoveryReadinessTransportFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		retry bool
	}{{"connection refused", syscall.ECONNREFUSED, true}, {"EOF", io.EOF, false}, {"configuration", errors.New("invalid transport configuration"), false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				lists := executionDiscoveryLists()
				bundle := executionDiscoveryBundle(t, executionDiscoveryTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return nil, tc.cause
					}
					return executionDiscoveryReply(t, 200, lists[r.URL.Path]), nil
				}))
				started := time.Now()
				ready, err := executionStartupClient(context.Background(), bundle, false)
				if tc.retry {
					require.NoError(t, err)
					require.NotNil(t, ready)
					require.Equal(t, 5, calls)
					require.Equal(t, time.Second, time.Since(started))
				} else {
					require.ErrorIs(t, err, tc.cause)
					require.Nil(t, ready)
					require.Equal(t, 1, calls)
					require.Zero(t, time.Since(started))
				}
			})
		})
	}
}
