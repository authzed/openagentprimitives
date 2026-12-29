//go:build darwin && arm64

package desktopcmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	apspicedb "github.com/authzed/openagentprimitives/cmd/oap/internal/spicedb"
	authzspicedb "github.com/authzed/openagentprimitives/pkg/authz/spicedb"
)

// newDesktopAuthzClient waits briefly for a newly booted cluster's connection
// path. Keep the retry inside NewAuthzClient's cluster branch: explicit
// SPICEDB_* overrides, password provisioning, and admin grants retain their
// normal single-attempt behavior.
func newDesktopAuthzClient(ctx context.Context, dial apspicedb.ClusterDialer, logf func(string, ...any)) (*authzspicedb.Client, func(), error) {
	return apspicedb.NewAuthzClient(ctx, func(ctx context.Context) (*authzspicedb.Client, func(), error) {
		// A stoppable timer bounds establishment without leaving a deadline on the
		// successful connection's context. Its caller owns that context until cleanup.
		attemptCtx, cancel := context.WithCancelCause(ctx)
		expires := time.Now().Add(45 * time.Second)
		var budgetMu sync.Mutex
		establishing := true
		budget := time.AfterFunc(45*time.Second, func() {
			budgetMu.Lock()
			defer budgetMu.Unlock()
			if establishing {
				cancel(context.DeadlineExceeded)
			}
		})
		defer budget.Stop()
		var lastErr error
		failed := func() (*authzspicedb.Client, func(), error) {
			cause := context.Cause(attemptCtx)
			cancel(cause)
			if lastErr != nil {
				return nil, nil, fmt.Errorf("waiting for Desktop authz connection: %w (last connection failure: %w)", cause, lastErr)
			}
			return nil, nil, cause
		}
		for attempt := 1; ; attempt++ {
			if !time.Now().Before(expires) {
				cancel(context.DeadlineExceeded)
			}
			if attemptCtx.Err() != nil {
				return failed()
			}
			cl, cleanup, err := dial(attemptCtx)
			if err == nil {
				// Serialize timer ownership transfer with its callback. An already
				// scheduled callback must not cancel the successful connection later.
				budgetMu.Lock()
				if !time.Now().Before(expires) {
					cancel(context.DeadlineExceeded)
				}
				establishing = false
				budget.Stop()
				ready := attemptCtx.Err() == nil
				budgetMu.Unlock()
				if ready {
					return cl, func() { cleanup(); cancel(context.Canceled) }, nil
				}
			}
			// Failed dials normally clean their own resources. Honor any ownership
			// explicitly returned as well, including a successful dial racing cancellation.
			if cleanup != nil {
				cleanup()
			}
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				lastErr = err
			}
			if attemptCtx.Err() != nil {
				return failed()
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !desktopAuthzConnectionTransient(err) {
				cancel(context.Canceled)
				return nil, nil, err
			}
			logf("configureHook: waiting for local authz connection (attempt %d; startup budget 45s)", attempt)
			timer := time.NewTimer(time.Second)
			select {
			case <-attemptCtx.Done():
				timer.Stop()
				return failed()
			case <-timer.C:
			}
		}
	})
}

func desktopAuthzConnectionTransient(err error) bool {
	if apierrors.IsServiceUnavailable(err) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	// client-go ForwardPorts formats the SPDY dial error with %s, losing its
	// type. Match only the observed kube-apiserver backend-proxy upgrade failure,
	// including its explicit transient status, rather than arbitrary upgrade text.
	for ; err != nil; err = errors.Unwrap(err) {
		text := err.Error()
		if strings.HasPrefix(text, "port-forward SpiceDB: error upgrading connection: unable to upgrade connection: error dialing backend: proxy error from ") &&
			(strings.HasSuffix(text, ", code 502: 502 Bad Gateway") || strings.HasSuffix(text, ", code 503: 503 Service Unavailable")) {
			return true
		}
	}
	return false
}
