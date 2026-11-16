//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	apspicedb "github.com/authzed/openagentprimitives/cmd/oap/internal/spicedb"
	authzspicedb "github.com/authzed/openagentprimitives/pkg/authz/spicedb"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

const startupBackend502 = "port-forward SpiceDB: error upgrading connection: unable to upgrade connection: error dialing backend: proxy error from 127.0.0.1:6443 while dialing 192.0.2.2:10250, code 502: 502 Bad Gateway"

func clearAuthzOverrides(t *testing.T) {
	t.Helper()
	t.Setenv(authzspicedb.EnvEndpoint, "")
	t.Setenv(authzspicedb.EnvToken, "")
}

// Removing the retry, failure cleanup, or retaining ownership after success
// breaks this test. The double stands in for cluster I/O only.
func TestDesktopAuthzStartupRetriesAndTransfersOwnership(t *testing.T) {
	clearAuthzOverrides(t)
	synctest.Test(t, func(t *testing.T) {
		attempts, cleaned := 0, 0
		var successCtx context.Context
		expected := &authzspicedb.Client{}
		dial := apspicedb.ClusterDialer(func(ctx context.Context) (*authzspicedb.Client, func(), error) {
			attempts++
			if attempts == 1 {
				return nil, func() { cleaned++ }, fmt.Errorf("wrapped: %w", errors.New(startupBackend502))
			}
			require.Equal(t, 1, cleaned, "failed ownership released before another attempt")
			successCtx = ctx
			return expected, func() { cleaned++ }, nil
		})
		cl, cleanup, err := newDesktopAuthzClient(context.Background(), dial, func(string, ...any) {})
		require.NoError(t, err)
		require.Same(t, expected, cl)
		require.Equal(t, 2, attempts)
		require.Equal(t, 1, cleaned)
		// Establishment budget must not cancel the successful connection later.
		time.Sleep(time.Minute)
		require.NoError(t, successCtx.Err())
		cleanup()
		require.Equal(t, 2, cleaned)
		require.ErrorIs(t, successCtx.Err(), context.Canceled)
	})
}

func TestDesktopAuthzStartupPermanentErrorsFailImmediately(t *testing.T) {
	clearAuthzOverrides(t)
	for _, cause := range []error{
		apierrors.NewUnauthorized("denied"), apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "token", errors.New("denied")),
		errors.New("invalid kubeconfig"), errors.New("port-forward SpiceDB: error upgrading connection: unable to upgrade connection: Unauthorized"),
		errors.New("spicedb client: code 502: 502 Bad Gateway"),
	} {
		t.Run(cause.Error(), func(t *testing.T) {
			attempts, cleaned := 0, 0
			_, _, err := newDesktopAuthzClient(context.Background(), func(context.Context) (*authzspicedb.Client, func(), error) {
				attempts++
				return nil, func() { cleaned++ }, cause
			}, func(string, ...any) {})
			require.ErrorIs(t, err, cause)
			require.Equal(t, 1, attempts)
			require.Equal(t, 1, cleaned)
		})
	}
}

func TestDesktopAuthzStartupBudgetAndCancellation(t *testing.T) {
	clearAuthzOverrides(t)
	for _, mode := range []string{"budget", "caller deadline", "cancel during wait", "cancel before dial", "blocked dial"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				expectedErr := context.DeadlineExceeded
				switch mode {
				case "caller deadline":
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 1500*time.Millisecond)
					defer stop()
				case "cancel during wait":
					time.AfterFunc(500*time.Millisecond, cancel)
					expectedErr = context.Canceled
				case "cancel before dial":
					cancel()
					expectedErr = context.Canceled
				}
				attempts, cleaned := 0, 0
				cause := errors.New(startupBackend502)
				started := time.Now()
				_, _, err := newDesktopAuthzClient(ctx, func(ctx context.Context) (*authzspicedb.Client, func(), error) {
					attempts++
					if mode == "blocked dial" {
						<-ctx.Done()
						return nil, func() { cleaned++ }, ctx.Err()
					}
					return nil, func() { cleaned++ }, cause
				}, func(string, ...any) {})
				require.ErrorIs(t, err, expectedErr)
				require.Equal(t, attempts, cleaned)
				require.LessOrEqual(t, time.Since(started), 45*time.Second)
				switch mode {
				case "cancel before dial":
					require.Zero(t, attempts)
				case "cancel during wait", "blocked dial":
					require.Equal(t, 1, attempts)
				case "caller deadline":
					require.Equal(t, 2, attempts)
				case "budget":
					require.Equal(t, 45, attempts)
					require.ErrorIs(t, err, cause)
				}
			})
		})
	}
}

func TestDesktopAuthzStartupClassifiesOnlyConnectionTransients(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"observed flattened backend502", errors.New(startupBackend502), true},
		{"wrapped typed503", fmt.Errorf("list pods: %w", apierrors.NewServiceUnavailable("booting")), true},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, true},
		{"forbidden", &apierrors.StatusError{ErrStatus: metav1.Status{Code: http.StatusForbidden}}, false},
		{"unclassified upgrade", errors.New("port-forward SpiceDB: error upgrading connection: forbidden"), false},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.retry, desktopAuthzConnectionTransient(tc.err)) })
	}
}

func TestDesktopAuthzStartupPreservesExplicitOverride(t *testing.T) {
	t.Setenv(authzspicedb.EnvEndpoint, "passthrough:///127.0.0.1:1")
	t.Setenv(authzspicedb.EnvToken, "synthetic-test-token")
	t.Setenv(authzspicedb.EnvInsecure, "true")
	cl, cleanup, err := newDesktopAuthzClient(context.Background(), func(context.Context) (*authzspicedb.Client, func(), error) {
		t.Fatal("explicit override must not invoke cluster dialer")
		return nil, nil, nil
	}, func(string, ...any) {})
	require.NoError(t, err)
	require.NotNil(t, cl)
	cleanup()
}

// Characterizes the actual client-go SPDY error flattening, then proves that
// the returned client remains usable for the caller's one admin grant.
func TestDesktopAuthzStartupActualSPDYBackend502ThenGrant(t *testing.T) {
	clearAuthzOverrides(t)
	var upgrades atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode(corev1.PodList{Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "booting-spicedb"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}}})
			if err != nil {
				t.Errorf("encode pod list: %v", err)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/portforward"):
			upgrades.Add(1)
			w.Header().Set("Connection", "close")
			http.Error(w, strings.TrimPrefix(startupBackend502, "port-forward SpiceDB: error upgrading connection: unable to upgrade connection: "), http.StatusBadGateway)
		default:
			t.Errorf("unexpected local API request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	writes := &startupGrantServer{}
	v1.RegisterPermissionsServiceServer(server, writes)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve gRPC: %v", err)
		}
	}()
	defer server.Stop()
	attempts, cleaned := 0, 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cl, cleanup, err := newDesktopAuthzClient(ctx, func(ctx context.Context) (*authzspicedb.Client, func(), error) {
		attempts++
		if attempts == 1 {
			cl, cleanup, err := apspicedb.DialViaPortForward(ctx, &kube.Bundle{REST: &rest.Config{Host: api.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}})
			require.ErrorContains(t, err, "error upgrading connection: unable to upgrade connection: error dialing backend:")
			return cl, cleanup, fmt.Errorf("wrapped actual error: %w", err)
		}
		cl, err := authzspicedb.NewClient(listener.Addr().String(), "synthetic-test-token", true)
		return cl, func() { require.NoError(t, cl.Close()); cleaned++ }, err
	}, func(string, ...any) {})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.EqualValues(t, 1, upgrades.Load())
	require.Zero(t, cleaned)
	require.NoError(t, cl.TouchPlatformAdmin(ctx, identity.CanonicalFromTrusted("local-admin", "test fixture")))
	require.EqualValues(t, 1, writes.count.Load())
	cleanup()
	require.Equal(t, 1, cleaned)
	require.Error(t, cl.TouchPlatformAdmin(ctx, identity.CanonicalFromTrusted("local-admin", "test fixture")))
	require.EqualValues(t, 1, writes.count.Load(), "cleanup closed the client before another write")
}

type startupGrantServer struct {
	v1.UnimplementedPermissionsServiceServer
	count atomic.Int32
}

func (s *startupGrantServer) WriteRelationships(context.Context, *v1.WriteRelationshipsRequest) (*v1.WriteRelationshipsResponse, error) {
	s.count.Add(1)
	return &v1.WriteRelationshipsResponse{}, nil
}

func TestDesktopAuthzStartupSuccessRacingCancellationCleansOwnership(t *testing.T) {
	clearAuthzOverrides(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleaned := 0
	cl, cleanup, err := newDesktopAuthzClient(ctx, func(context.Context) (*authzspicedb.Client, func(), error) {
		cancel()
		return &authzspicedb.Client{}, func() { cleaned++ }, nil
	}, func(string, ...any) {})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, cl)
	require.Nil(t, cleanup)
	require.Equal(t, 1, cleaned)
}

func TestDesktopAuthzStartupRetainsFailureFinishingAtDeadline(t *testing.T) {
	clearAuthzOverrides(t)
	synctest.Test(t, func(t *testing.T) {
		cause := errors.New(startupBackend502)
		cleaned := 0
		_, _, err := newDesktopAuthzClient(context.Background(), func(context.Context) (*authzspicedb.Client, func(), error) {
			time.Sleep(45 * time.Second)
			synctest.Wait() // budget cancellation wins before the completed failure returns
			return nil, func() { cleaned++ }, cause
		}, func(string, ...any) {})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, cause)
		require.Equal(t, 1, cleaned)
	})
}
