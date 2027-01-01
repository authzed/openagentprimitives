package sessionhold_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	memorypkg "github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The human decision caller has hold-status access but cannot read/create
// arbitrary ConfigMaps. Only operator reconciliation owns witness completion.
type witnessForbiddenClient struct{ client.Client }

func (c witnessForbiddenClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, key.Name, fmt.Errorf("decision caller cannot read witnesses"))
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
func (c witnessForbiddenClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), fmt.Errorf("decision caller cannot create witnesses"))
	}
	return c.Client.Create(ctx, obj, opts...)
}
func TestDecideReleaseDoesNotRequireWitnessPermissions(t *testing.T) {
	for _, cascade := range []bool{false, true} {
		t.Run(fmt.Sprintf("cascade=%t", cascade), func(t *testing.T) {
			ctx := context.Background()
			root := treeSession("release-root", "", "")
			rootHold := holdOn("release-root-hold", "release-root", "manual", api.SessionHoldPhaseActive)
			rootHold.Status.InteractionRef = "request"
			objs := []client.Object{root, rootHold}
			if cascade {
				objs = append(objs, treeSession("release-child-a", "release-root", "release-root"), treeSession("release-child-b", "release-root", "release-root"))
			}
			c, operator, _ := newFixture(t, memorypkg.NewLocal(inmem.NewBackend()), objs...)
			_, err := reconcileNamed(t, operator, rootHold.Name)
			require.NoError(t, err)
			decision := *operator
			decision.Client = witnessForbiddenClient{Client: c}
			decision.APIReader = decision.Client
			out, err := decision.Decide(ctx, approveDecisionFor(root.Name, "request"))
			require.NoError(t, err)
			require.Equal(t, channelevents.OutcomeApproved, out.Result)
			holds := listHolds(t, c)
			expected := 1
			if cascade {
				expected = 3
			}
			require.Len(t, holds, expected)
			for _, h := range holds {
				require.True(t, h.IsReleased())
				require.NotEmpty(t, h.Status.ReleaseNonce)
				require.Nil(t, h.Status.ReleasedAt)
				require.Empty(t, h.Status.ReleaseWitnessUID)
				fenced, err := executionlease.HoldFencesCall(ctx, c, &h, metav1.NewTime(time.Now().Add(time.Hour)))
				require.NoError(t, err)
				require.True(t, fenced, "even later calls remain denied until operator completes the boundary")
				_, err = reconcileNamed(t, operator, h.Name)
				require.NoError(t, err)
				current := getHoldNamed(t, c, h.Name)
				require.NotEmpty(t, current.Status.ReleaseWitnessUID)
				require.NotNil(t, current.Status.ReleasedAt)
				fenced, err = executionlease.HoldFencesCall(ctx, c, current, metav1.NewTime(time.Now().Add(time.Hour)))
				require.NoError(t, err)
				require.False(t, fenced)
			}
		})
	}
}
