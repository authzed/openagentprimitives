package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// The watcher offers every channel-attached session on every tick, and one
// session whose prompt could not be retired does not cost the next one its turn.
func TestSessionWatcherRetiresInteractionsPerSession(t *testing.T) {
	cli := fake.NewClientBuilder().WithScheme(makeScheme()).
		WithObjects(idleSession("s1"), idleSession("s2")).
		WithStatusSubresource(&spiceboxv1alpha1.AgentSession{}).Build()
	res := &staticSenderResolver{sender: &defaultKindSender{}}
	w := newSessionWatcher(cli, res, newStatusWatchdog(cli, res))
	var offered, logged []string
	w.retireInteractions = func(_ context.Context, s *spiceboxv1alpha1.AgentSession) error {
		offered = append(offered, s.Name)
		if s.Name == "s1" {
			return errors.New("bus unavailable")
		}
		return nil
	}

	logger := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
	w.reconcile(context.Background(), logger)

	assert.Equal(t, []string{"s1", "s2"}, offered)
	all := strings.Join(logged, "\n")
	assert.Contains(t, all, "default/s1")
	assert.Contains(t, all, "bus unavailable")
}
