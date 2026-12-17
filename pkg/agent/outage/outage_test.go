package outage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/pkg/agent/outage"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// fast has the production shape, small enough to watch the budget run out.
var fast = outage.Schedule{Initial: time.Millisecond, Cap: 4 * time.Millisecond, Budget: 40 * time.Millisecond}

func TestScheduleCreate(t *testing.T) {
	gr := spiceboxv1alpha1.Resource("artifactrenders")
	unreachable := apierrors.NewInternalError(errors.New("failed calling webhook: no endpoints available"))
	denied := apierrors.NewForbidden(gr, "ar", errors.New("not your session"))
	exists := apierrors.NewAlreadyExists(gr, "ar")

	cases := []struct {
		name string
		// refusals are returned by successive creates; after them the create is
		// admitted, unless alwaysLast repeats the final one forever.
		refusals     []error
		alwaysLast   bool
		wantErr      error
		wantAttempts int // 0 means "more than one"
	}{
		{name: "server healthy: created on the first attempt", wantAttempts: 1},
		{name: "webhook unreachable, then back: retried until admitted", refusals: []error{unreachable, unreachable}, wantAttempts: 3},
		{name: "outage outlasts the budget: the original error is returned", refusals: []error{unreachable}, alwaysLast: true, wantErr: unreachable},
		{name: "admission denial: returned at once, never retried", refusals: []error{denied}, alwaysLast: true, wantErr: denied, wantAttempts: 1},
		{name: "name already taken on the first attempt: returned, it is not ours", refusals: []error{exists}, alwaysLast: true, wantErr: exists, wantAttempts: 1},
		{name: "already exists after an outage error: the earlier create landed, so success", refusals: []error{unreachable, exists}, alwaysLast: true, wantAttempts: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
			attempts := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					attempts++
					switch {
					case attempts <= len(tc.refusals):
						return tc.refusals[attempts-1]
					case tc.alwaysLast:
						return tc.refusals[len(tc.refusals)-1]
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()

			err := fast.Create(context.Background(), c, &spiceboxv1alpha1.ArtifactRender{
				ObjectMeta: metav1.ObjectMeta{Name: "ar", Namespace: "default"},
			})
			assert.Equal(t, tc.wantErr, err)
			if tc.wantAttempts == 0 {
				assert.Greater(t, attempts, 1, "an outage must be waited out, not abandoned on the first refusal")
			} else {
				assert.Equal(t, tc.wantAttempts, attempts)
			}
		})
	}
}

// A cancelled caller must not sit out the rest of the budget.
func TestScheduleCreate_StopsWhenTheContextEnds(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	unreachable := apierrors.NewInternalError(errors.New("failed calling webhook"))
	ctx, cancel := context.WithCancel(context.Background())
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			cancel()
			return unreachable
		},
	}).Build()

	start := time.Now()
	err := outage.Schedule{Initial: time.Minute, Cap: time.Minute, Budget: time.Hour}.Create(ctx, c,
		&spiceboxv1alpha1.ArtifactRender{ObjectMeta: metav1.ObjectMeta{Name: "ar", Namespace: "default"}})
	assert.Equal(t, unreachable, err, "the write's own error is the useful one")
	assert.Less(t, time.Since(start), 30*time.Second)
}
