package browsertoolbox_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/browsertoolbox"
	"github.com/authzed/openagentprimitives/pkg/controllers/testfixtures"
)

// classUsing is an AgentClass referencing toolbox, whose resolved settings put
// it on provider with operatorDefault as the review-model default. An empty
// provider leaves the effective settings unresolved.
func classUsing(name, toolbox, provider, operatorDefault string) *spiceboxv1alpha1.AgentClass {
	ac := &spiceboxv1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentClassSpec{
			BrowserToolboxes: []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: toolbox}},
		},
	}
	if provider != "" {
		ac.Status.EffectiveSettings = &spiceboxv1alpha1.EffectiveSettings{
			Model: spiceboxv1alpha1.ModelConfig{Provider: provider, Name: "main-model"},
			Authz: spiceboxv1alpha1.EffectiveAuthz{BrowserActionReviewModel: operatorDefault},
		}
	}
	return ac
}

// TestBrowserToolbox_ReviewModelResolved: the toolbox says, per the classes
// that use it, whether a model reviews its browser actions, resolved the way
// the runner resolves it (toolbox model, settings default, provider's fast
// model). Without one every uncleared action asks a person; the condition is
// what makes that visible, and it never affects Valid.
func TestBrowserToolbox_ReviewModelResolved(t *testing.T) {
	cases := []struct {
		name       string
		toolboxRev *spiceboxv1alpha1.BrowserActionReview
		classes    []client.Object
		wantStatus metav1.ConditionStatus
		wantMsg    string
	}{
		{
			name:       "no class uses it: True",
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "anthropic class: its fast model, True",
			classes:    []client.Object{classUsing("ac-anthropic", "btb", "anthropic", "")},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "openrouter class with no default: False naming the class",
			classes:    []client.Object{classUsing("ac-router", "btb", "openrouter", ""), classUsing("ac-anthropic", "btb", "anthropic", "")},
			wantStatus: metav1.ConditionFalse,
			wantMsg:    "AgentClass ac-router",
		},
		{
			name:       "openrouter class with a settings default: True",
			classes:    []client.Object{classUsing("ac-router", "btb", "openrouter", "anthropic/claude-haiku-4.5")},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "openrouter class, model set on the toolbox: True",
			toolboxRev: &spiceboxv1alpha1.BrowserActionReview{Model: "anthropic/claude-haiku-4.5"},
			classes:    []client.Object{classUsing("ac-router", "btb", "openrouter", "")},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "class not resolved yet, or using another toolbox: not judged, True",
			classes:    []client.Object{classUsing("ac-pending", "btb", "", ""), classUsing("ac-other", "other-btb", "openrouter", "")},
			wantStatus: metav1.ConditionTrue,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			btb := &spiceboxv1alpha1.BrowserToolbox{
				ObjectMeta: metav1.ObjectMeta{Name: "btb", Namespace: "default"},
				Spec: spiceboxv1alpha1.BrowserToolboxSpec{Access: spiceboxv1alpha1.BrowserAccess{
					Mode: "allowlist", Sites: []spiceboxv1alpha1.BrowserSite{{Host: "example.com"}},
				}},
			}
			btb.Spec.ActionReview = tc.toolboxRev
			c := fake.NewClientBuilder().WithScheme(testfixtures.NewScheme(t)).
				WithStatusSubresource(&spiceboxv1alpha1.BrowserToolbox{}).
				WithObjects(append([]client.Object{btb}, tc.classes...)...).Build()
			r := &browsertoolbox.Reconciler{Client: c}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "btb"}})
			require.NoError(t, err)

			var got spiceboxv1alpha1.BrowserToolbox
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "btb"}, &got))
			cond := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.BrowserToolboxConditionReviewModelResolved)
			require.NotNil(t, cond, "ReviewModelResolved condition")
			assert.Equal(t, tc.wantStatus, cond.Status)
			if tc.wantStatus == metav1.ConditionFalse {
				assert.Equal(t, spiceboxv1alpha1.ReasonBrowserToolboxNoReviewModel, cond.Reason)
				assert.Contains(t, cond.Message, tc.wantMsg)
				assert.NotContains(t, cond.Message, "ac-anthropic", "a class that resolves a model is not named")
			}
			valid := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.BrowserToolboxConditionValid)
			require.NotNil(t, valid)
			assert.Equal(t, metav1.ConditionTrue, valid.Status, "a missing review model never makes the toolbox invalid")
		})
	}
}
