// pkg/controllers/agentclass/browsertoolbox_dup_test.go
//
// spec.browserToolboxes refuses a repeated name or ref. The CRD schema refuses
// a repeated name at admission (listMapKey=name); a repeated ref is refused
// only here, by the controller. The fake client skips schema validation, so
// both rows reach the controller.
package agentclass_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

func browserToolboxObj(name string) *spiceboxv1alpha1.BrowserToolbox {
	return &spiceboxv1alpha1.BrowserToolbox{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: spiceboxv1alpha1.BrowserToolboxSpec{
			Access: spiceboxv1alpha1.BrowserAccess{
				Mode:  "allowlist",
				Sites: []spiceboxv1alpha1.BrowserSite{{Host: "example.com"}},
			},
		},
		Status: spiceboxv1alpha1.BrowserToolboxStatus{Conditions: []metav1.Condition{{
			Type:               spiceboxv1alpha1.BrowserToolboxConditionValid,
			Status:             metav1.ConditionTrue,
			Reason:             "SpecOK",
			LastTransitionTime: metav1.Now(),
		}}},
	}
}

func TestAgentClass_BrowserToolboxes_Duplicates(t *testing.T) {
	cases := []struct {
		name       string
		refs       []spiceboxv1alpha1.AgentClassBrowserToolboxRef
		wantStatus metav1.ConditionStatus
		wantMsg    string
	}{
		{
			name:       "distinct names and refs: Valid=True",
			refs:       []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: "btb-a"}, {Name: "docs", Ref: "btb-b"}},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "repeated name: Valid=False/BrowserToolboxInvalid naming the name",
			refs:       []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: "btb-a"}, {Name: "web", Ref: "btb-b"}},
			wantStatus: metav1.ConditionFalse,
			wantMsg:    `browserToolboxes["web"]: name is used by more than one entry`,
		},
		{
			name:       "repeated ref: Valid=False/BrowserToolboxInvalid naming both entries",
			refs:       []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: "btb-a"}, {Name: "docs", Ref: "btb-a"}},
			wantStatus: metav1.ConditionFalse,
			wantMsg:    `browserToolboxes["docs"]: BrowserToolbox/btb-a is already referenced by browserToolboxes["web"]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ac := agentUIClass("ac-btb-dup", nil)
			ac.Spec.BrowserToolboxes = tc.refs
			cond := reconcileAgentUIClass(t, "ac-btb-dup",
				[]client.Object{ac, browserToolboxObj("btb-a"), browserToolboxObj("btb-b")}...)
			assert.Equal(t, tc.wantStatus, cond.Status, "Valid status; message=%q", cond.Message)
			if tc.wantStatus == metav1.ConditionFalse {
				assert.Equal(t, spiceboxv1alpha1.ReasonAgentClassBrowserToolboxInvalid, cond.Reason)
				assert.Contains(t, cond.Message, tc.wantMsg)
			}
		})
	}
}
