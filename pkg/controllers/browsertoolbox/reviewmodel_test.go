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
	"github.com/authzed/openagentprimitives/pkg/platform/settings"
)

// classUsing is an AgentClass referencing toolbox, whose resolved settings put
// it on provider with operatorDefault as the review-model default for that
// provider. An empty provider leaves the effective settings unresolved.
func classUsing(name, toolbox, provider, operatorDefault string) *spiceboxv1alpha1.AgentClass {
	return classWithLimits(name, toolbox, provider, operatorDefault, nil)
}

// classWithLimits is classUsing whose settings also carry model limits.
func classWithLimits(name, toolbox, provider, operatorDefault string, limits *spiceboxv1alpha1.EffectiveModelLimits) *spiceboxv1alpha1.AgentClass {
	ac := &spiceboxv1alpha1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.AgentClassSpec{
			BrowserToolboxes: []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: toolbox}},
		},
	}
	if provider != "" {
		ac.Status.EffectiveSettings = &spiceboxv1alpha1.EffectiveSettings{
			Model:       spiceboxv1alpha1.ModelConfig{Provider: provider, Name: "main-model"},
			Authz:       spiceboxv1alpha1.EffectiveAuthz{BrowserActionReviewModel: operatorDefault},
			ModelLimits: limits,
		}
	}
	return ac
}

// classResolved is an AgentClass referencing toolbox on provider, whose
// effective settings are resolved from cluster settings carrying
// reviewDefaults as the per-provider review-model defaults.
func classResolved(t *testing.T, name, toolbox, provider string, reviewDefaults map[string]string) *spiceboxv1alpha1.AgentClass {
	t.Helper()
	eff, _ := settings.Resolve(settings.Inputs{
		Cluster: &spiceboxv1alpha1.SettingsSpec{Defaults: &spiceboxv1alpha1.SettingsDefaults{
			Authz: &spiceboxv1alpha1.DefaultAuthz{BrowserActionReviewModel: reviewDefaults},
		}},
		ClassModel: &spiceboxv1alpha1.ModelConfig{Provider: provider, Name: "main-model"},
	})
	st := eff.ToStatus()
	ac := classUsing(name, toolbox, "", "")
	ac.Status.EffectiveSettings = &st
	return ac
}

// classWithModel sets ac's resolved model name.
func classWithModel(ac *spiceboxv1alpha1.AgentClass, model string) *spiceboxv1alpha1.AgentClass {
	ac.Status.EffectiveSettings.Model.Name = model
	return ac
}

// TestBrowserToolbox_ReviewModelResolved: the toolbox says, per the classes
// that use it, whether a model reviews its browser actions, resolved the way
// the runner resolves it (toolbox model, settings default for the provider,
// provider's fast model, each only if the model limits permit it, else the
// session's own model). A class that falls back to its own model is named;
// one with no model at all makes the condition False. It never affects Valid.
func TestBrowserToolbox_ReviewModelResolved(t *testing.T) {
	cases := []struct {
		name       string
		toolboxRev *spiceboxv1alpha1.BrowserActionReview
		classes    []client.Object
		wantStatus metav1.ConditionStatus
		wantReason string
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
			name:       "openrouter class with no default: its own model reviews, True naming the class",
			classes:    []client.Object{classUsing("ac-router", "btb", "openrouter", ""), classUsing("ac-anthropic", "btb", "anthropic", "")},
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonBrowserToolboxSessionModelReviews,
			wantMsg:    "AgentClass ac-router reviews this toolbox's browser actions with its own session model",
		},
		{
			name: "anthropic class whose fast model is denied: its own model reviews, True naming the class",
			classes: []client.Object{classWithLimits("ac-denied", "btb", "anthropic", "",
				&spiceboxv1alpha1.EffectiveModelLimits{DeniedModels: []string{"claude-haiku-5-5"}}), classUsing("ac-anthropic", "btb", "anthropic", "")},
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonBrowserToolboxSessionModelReviews,
			wantMsg:    "AgentClass ac-denied",
		},
		{
			name: "a catalog without the default or the fast model: its own model reviews",
			classes: []client.Object{classWithLimits("ac-catalog", "btb", "anthropic", "claude-sonnet-4-6",
				&spiceboxv1alpha1.EffectiveModelLimits{Catalog: true, CatalogModels: []string{"main-model"}})},
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonBrowserToolboxSessionModelReviews,
			wantMsg:    "AgentClass ac-catalog",
		},
		{
			name:       "openrouter class with no model of its own and no default: False naming the class",
			classes:    []client.Object{classWithModel(classUsing("ac-router", "btb", "openrouter", ""), ""), classUsing("ac-anthropic", "btb", "anthropic", "")},
			wantStatus: metav1.ConditionFalse,
			wantReason: spiceboxv1alpha1.ReasonBrowserToolboxNoReviewModel,
			wantMsg:    "no model reviews this toolbox's browser actions for AgentClass ac-router",
		},
		{
			// The settings default is keyed by provider: an entry for
			// openrouter never reaches an anthropic class, which gets its
			// provider's fast model instead of a model id meant for another
			// provider.
			name:       "anthropic class, a default only for openrouter: its fast model, True",
			classes:    []client.Object{classResolved(t, "ac-mismatch", "btb", "anthropic", map[string]string{"openrouter": "anthropic/claude-haiku-4.5"})},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "openrouter class, a default only for anthropic: its own model reviews, True naming the class",
			classes:    []client.Object{classResolved(t, "ac-mismatch", "btb", "openrouter", map[string]string{"anthropic": "claude-haiku-5-5"})},
			wantStatus: metav1.ConditionTrue,
			wantReason: spiceboxv1alpha1.ReasonBrowserToolboxSessionModelReviews,
			wantMsg:    "AgentClass ac-mismatch",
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
			wantReason := tc.wantReason
			if wantReason == "" {
				wantReason = spiceboxv1alpha1.ReasonBrowserToolboxReviewModelResolved
			}
			assert.Equal(t, wantReason, cond.Reason)
			if tc.wantMsg != "" {
				assert.Contains(t, cond.Message, tc.wantMsg)
				assert.NotContains(t, cond.Message, "ac-anthropic", "a class that resolves a review model is not named")
			}
			valid := meta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.BrowserToolboxConditionValid)
			require.NotNil(t, valid)
			assert.Equal(t, metav1.ConditionTrue, valid.Status, "a missing review model never makes the toolbox invalid")
		})
	}
}
