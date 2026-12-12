package subagentrequest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz"
)

type recordingSweeper struct {
	calls   []string
	slotErr error
}

func (s *recordingSweeper) DeleteSlotGrants(_ context.Context, ns, name string) error {
	s.calls = append(s.calls, "slot:"+ns+"/"+name)
	return s.slotErr
}

func (s *recordingSweeper) DeleteDataSlotGrants(_ context.Context, ns, name string) error {
	s.calls = append(s.calls, "data:"+ns+"/"+name)
	return nil
}

// finishHeldChild sweeps a child's name of a dead predecessor's tuples and
// writes its plan-gate root only while the child is held for THIS request
// (created by it and not yet released), and releases it last. A child held for
// another creator, or already released, is never touched: the first is not
// this request's, and the second may already hold the grants this controller
// wrote for it. A failed sweep fails closed and keeps the hold.
func TestFinishHeldChild(t *testing.T) {
	sr := &v1.SubagentRequest{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "req", UID: "uid-req"}}
	parent := &v1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "demo-parent"}}
	childWithHold := func(hold string) *v1.AgentSession {
		c := &v1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "req-child"}}
		if hold != "" {
			c.Annotations = map[string]string{v1.AnnotationOperatorStartHold: hold}
		}
		return c
	}
	cases := []struct {
		name         string
		child        *v1.AgentSession
		slotErr      error
		wantErr      bool
		wantCalls    []string
		wantRoot     bool
		wantReleased bool
	}{
		{name: "held for this request: swept, root written, then released",
			child: childWithHold(childStartHold(sr)), wantRoot: true, wantReleased: true,
			wantCalls: []string{"slot:ns/req-child", "data:ns/req-child"}},
		{name: "held for another request: untouched",
			child: childWithHold(v1.OperatorStartHoldFor("SubagentRequest", "uid-other"))},
		{name: "already released: untouched", child: childWithHold("")},
		{name: "sweep error: fails closed, no root, hold kept", child: childWithHold(childStartHold(sr)),
			slotErr: errors.New("spicedb down"), wantErr: true, wantCalls: []string{"slot:ns/req-child"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(tc.child.DeepCopy()).Build()
			sw := &recordingSweeper{slotErr: tc.slotErr}
			var roots []string
			r := &Reconciler{Client: c, SlotSweeper: sw,
				DeriveChildPlanRoot: func(_ context.Context, _, child authz.SessionRef) error {
					roots = append(roots, child.Name)
					return nil
				}}

			err := r.finishHeldChild(context.Background(), sr, parent, tc.child.DeepCopy(), false)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls, sw.calls)
			assert.Equal(t, tc.wantRoot, len(roots) == 1, "plan root written")
			var got v1.AgentSession
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(tc.child), &got))
			_, held := v1.OperatorStartHold(&got)
			_, wasHeld := v1.OperatorStartHold(tc.child)
			assert.Equal(t, wasHeld && !tc.wantReleased, held, "hold after the call")
		})
	}
}
