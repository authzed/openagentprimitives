package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSoleAgentSessionOwner(t *testing.T) {
	gv := SchemeBuilder.GroupVersion.String()
	own := metav1.OwnerReference{APIVersion: gv, Kind: "AgentSession", Name: "sess", UID: "uid-sess"}
	sibling := metav1.OwnerReference{APIVersion: gv, Kind: "AgentSession", Name: "victim", UID: "uid-victim"}
	foreign := metav1.OwnerReference{APIVersion: "other.io/v1", Kind: "AgentSession", Name: "victim", UID: "uid-victim"}
	other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "uid-cm"}

	cases := []struct {
		name   string
		refs   []metav1.OwnerReference
		wantOK bool
	}{
		{name: "one AgentSession owner: that owner", refs: []metav1.OwnerReference{own}, wantOK: true},
		{name: "one AgentSession owner beside a non-session owner: that owner", refs: []metav1.OwnerReference{other, own}, wantOK: true},
		{name: "no owners: none", refs: nil},
		{name: "own then sibling: ambiguous, none", refs: []metav1.OwnerReference{own, sibling}},
		{name: "sibling then own: ambiguous, none", refs: []metav1.OwnerReference{sibling, own}},
		{name: "own plus a foreign-group AgentSession: ambiguous, none", refs: []metav1.OwnerReference{own, foreign}},
		{name: "only a foreign-group AgentSession: none", refs: []metav1.OwnerReference{foreign}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := SoleAgentSessionOwner(tc.refs)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, own, got)
			} else {
				assert.Empty(t, got.Name)
			}
		})
	}
}
