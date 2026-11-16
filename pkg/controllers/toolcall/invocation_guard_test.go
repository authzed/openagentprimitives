package toolcall

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type handoffLeaseRuntime struct {
	*invocationRuntime
	entered chan struct{}
	failure string
}

func (r *handoffLeaseRuntime) ExecutionChallenge(ctx context.Context, _ sandboxkinds.Handle, _ executionlease.Scope, _ time.Time) (executionlease.RenewalRequest, error) {
	close(r.entered)
	<-ctx.Done()
	err := fmt.Errorf("delayed host challenge: %w", ctx.Err())
	if r.failure == "denial" {
		err = fmt.Errorf("synthetic authority denial racing handoff")
	}
	if r.failure == "joined denial" {
		err = errors.Join(err, fmt.Errorf("synthetic authority denial racing handoff"))
	}
	return executionlease.RenewalRequest{}, err
}

func TestInvocationGuardHandoffCancellationDoesNotRevoke(t *testing.T) {
	for _, name := range []string{"intentional handoff", "parent cancellation", "denial", "joined denial"} {
		t.Run(name, func(t *testing.T) {
			r, tc, resolved, physical := invocationFixture(t)
			binding, err := r.resolveExecutionBinding(context.Background(), tc, resolved)
			binding.stop()
			require.NoError(t, err)
			parent, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			host := &handoffLeaseRuntime{invocationRuntime: physical, entered: make(chan struct{}), failure: name}
			_, stop := r.guardInvocation(parent, tc, host, binding.handle)
			select {
			case <-host.entered:
			case <-time.After(4 * time.Second):
				stop()
				t.Fatal("renewal did not enter delayed host challenge")
			}
			if name == "parent cancellation" {
				cancelParent()
			}
			stop()
			physical.mu.Lock()
			revoked := physical.revoked
			physical.mu.Unlock()
			if name == "intentional handoff" {
				assert.False(t, revoked, "finishing a binding must not revoke its own live guest")
			} else {
				assert.True(t, revoked, "parent cancellation and genuine denial must still revoke during handoff")
			}
		})
	}
}
