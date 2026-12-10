//go:build integration

// Reconcile-level coverage for AgentClassConditionSlotOccupancyFits against a
// real API server: a class whose browser can reach only one site at a time
// says so on a condition of its own and stays Valid.
package agentclass_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentclass"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

func TestReconcile_SlotOccupancyFitsCondition(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := &agentclass.Reconciler{Client: env.Client, APIReader: env.Client}

	if err := env.Client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-creds", Namespace: "default"},
		Data:       map[string][]byte{"api-key": []byte("sk")},
	}); err != nil {
		require.True(t, apierrors.IsAlreadyExists(err), "create llm-creds: %v", err)
	}

	// One valid browser toolbox the browser classes below reference.
	btb := &spiceboxv1alpha1.BrowserToolbox{
		ObjectMeta: metav1.ObjectMeta{Name: "occupancy-btb", Namespace: "default"},
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode:  "allowlist",
				Sites: []spiceboxv1alpha1.BrowserSite{{Host: "example.com"}},
			},
		},
	}
	require.NoError(t, env.Client.Create(ctx, btb), "create BrowserToolbox")
	btb.Status = spiceboxv1alpha1.BrowserToolboxStatus{Conditions: []metav1.Condition{{
		Type: spiceboxv1alpha1.BrowserToolboxConditionValid, Status: metav1.ConditionTrue,
		Reason: spiceboxv1alpha1.ReasonBrowserToolboxValid, LastTransitionTime: metav1.Now(),
	}}}
	require.NoError(t, env.Client.Status().Update(ctx, btb), "stamp BrowserToolbox Valid")

	webHostSlot := func(occupancy string) *spiceboxv1alpha1.AuthzBlock {
		return &spiceboxv1alpha1.AuthzBlock{Slots: []spiceboxv1alpha1.AuthzSlot{{
			ResourceType: "web_host",
			Description:  "A web host the browser may act on",
			Permission:   "act",
			Occupancy:    occupancy,
		}}}
	}
	browserRef := []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: "occupancy-btb"}}

	cases := []struct {
		name        string
		class       string
		authz       *spiceboxv1alpha1.AuthzBlock
		browser     []spiceboxv1alpha1.AgentClassBrowserToolboxRef
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage string
	}{
		{
			name:        "browser class with the web host slot left single: False, and says how to change it",
			class:       "ac-occupancy-single",
			authz:       webHostSlot(""),
			browser:     browserRef,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  spiceboxv1alpha1.ReasonSlotOccupancySingleOnMultiResource,
			wantMessage: "web_host (one website at a time)",
		},
		{
			name:       "browser class with the web host slot multi: True",
			class:      "ac-occupancy-multi",
			authz:      webHostSlot("multi"),
			browser:    browserRef,
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonSlotOccupancyFits,
		},
		{
			name:       "class with no browser toolbox: True",
			class:      "ac-occupancy-nobrowser",
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonSlotOccupancyFits,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := newClass(tc.class)
			ac.Spec.Authz = tc.authz
			ac.Spec.BrowserToolboxes = tc.browser
			require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")

			key := types.NamespacedName{Namespace: "default", Name: tc.class}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err, "Reconcile")

			var got spiceboxv1alpha1.AgentClass
			require.NoError(t, env.Client.Get(ctx, key, &got), "Get AgentClass")

			valid := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionValid)
			require.NotNil(t, valid, "Valid condition")
			require.Equal(t, metav1.ConditionTrue, valid.Status,
				"a single-occupancy slot never blocks readiness: %s", valid.Message)

			fits := findCondition(got.Status.Conditions, spiceboxv1alpha1.AgentClassConditionSlotOccupancyFits)
			require.NotNil(t, fits, "SlotOccupancyFits must always be set")
			assert.Equal(t, tc.wantStatus, fits.Status)
			assert.Equal(t, tc.wantReason, fits.Reason)
			if tc.wantMessage != "" {
				assert.Contains(t, fits.Message, tc.wantMessage)
				assert.Contains(t, fits.Message, "set occupancy: multi on the slot")
			}
		})
	}
}
