package subagentrequest

import (
	"context"
	"testing"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type missingCachedChild struct {
	client.Client
	child client.ObjectKey
}

func (c missingCachedChild) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*v1.AgentSession); ok && key == c.child {
		return apierrors.NewNotFound(schema.GroupResource{Group: v1.SchemeBuilder.GroupVersion.Group, Resource: "agentsessions"}, key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

type unavailableChildReader struct{ client.Reader }

func (c unavailableChildReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return apierrors.NewServiceUnavailable("synthetic authoritative read unavailable")
}

// A cached absence can race the child Create even while the API object is live.
// Only fresh, successful absence evidence may permanently fail a delegation.
func TestReconcileChildConfirmsCachedAbsenceAuthoritatively(t *testing.T) {
	for _, name := range []string{"completed live child", "running live child", "confirmed absent child", "authoritative read failure", "reader not configured"} {
		t.Run(name, func(t *testing.T) {
			req := requestWithChild(t, "cache-request", "parent", "worker", "cache-child")
			child := parentSession(t, "cache-child", "worker")
			child.Status.Phase = v1.AgentSessionPhaseSucceeded
			child.Status.Result = &v1.AgentResult{Summary: "gadget-x"}
			objects := []client.Object{req, child}
			if name == "confirmed absent child" {
				objects = objects[:1]
			}
			if name == "running live child" {
				child.Status.Phase = v1.AgentSessionPhaseRunning
				child.Status.Result = nil
			}
			r, authoritative := newReconciler(t, objects...)
			key := types.NamespacedName{Namespace: "ns", Name: child.Name}
			r.Client = missingCachedChild{Client: authoritative, child: key}
			r.APIReader = authoritative
			if name == "authoritative read failure" {
				r.APIReader = unavailableChildReader{Reader: authoritative}
			}
			if name == "reader not configured" {
				r.APIReader = nil
			}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(req)})
			var got v1.SubagentRequest
			require.NoError(t, authoritative.Get(context.Background(), client.ObjectKeyFromObject(req), &got))
			switch name {
			case "authoritative read failure", "reader not configured":
				require.Error(t, err)
				assert.Equal(t, v1.SubagentRequestPhaseRunning, got.Status.Phase)
				assert.Empty(t, got.Status.FailureReason)
			case "confirmed absent child":
				require.NoError(t, err)
				assert.Equal(t, v1.SubagentRequestPhaseFailed, got.Status.Phase)
				assert.Equal(t, "ChildVanished", got.Status.FailureReason)
			case "completed live child":
				require.NoError(t, err)
				assert.Equal(t, v1.SubagentRequestPhaseSucceeded, got.Status.Phase)
				assert.Equal(t, "gadget-x", got.Status.Result)
			case "running live child":
				require.NoError(t, err)
				assert.Equal(t, v1.SubagentRequestPhaseRunning, got.Status.Phase)
				assert.Empty(t, got.Status.FailureReason)
			}
		})
	}
}
