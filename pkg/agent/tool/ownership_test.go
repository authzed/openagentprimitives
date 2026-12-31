package tool_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// A runner writes its objects' ownerReferences itself, so "is this mine?"
// must hold only for an object with exactly one AgentSession owner that is
// the caller by name and UID. Two owners belong to neither: otherwise a runner
// could append a sibling as a second owner and the sibling would treat the
// object as its own.
func TestOwnedBySession(t *testing.T) {
	gv := spiceboxv1alpha1.SchemeBuilder.GroupVersion.String()
	sess := &tool.SessionContext{Name: "sess", AgentSessionUID: "uid-sess"}
	ref := func(apiVersion, name, uid string) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: apiVersion, Kind: "AgentSession", Name: name, UID: k8stypes.UID(uid)}
	}
	own := ref(gv, "sess", "uid-sess")
	attacker := ref(gv, "attacker", "uid-attacker")

	cases := []struct {
		name string
		refs []metav1.OwnerReference
		sess *tool.SessionContext
		want bool
	}{
		{name: "sole owner is the caller: mine", refs: []metav1.OwnerReference{own}, sess: sess, want: true},
		{name: "caller's name with another UID: not mine", refs: []metav1.OwnerReference{ref(gv, "sess", "uid-old")}, sess: sess},
		{name: "another session is the sole owner: not mine", refs: []metav1.OwnerReference{attacker}, sess: sess},
		{name: "attacker then caller: ambiguous, not mine", refs: []metav1.OwnerReference{attacker, own}, sess: sess},
		{name: "caller then attacker: ambiguous, not mine", refs: []metav1.OwnerReference{own, attacker}, sess: sess},
		{name: "caller plus a foreign-group AgentSession: ambiguous, not mine", refs: []metav1.OwnerReference{own, ref("other.io/v1", "attacker", "uid-attacker")}, sess: sess},
		{name: "no owners: not mine", sess: sess},
		{name: "nil session: not mine", refs: []metav1.OwnerReference{own}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tool.OwnedBySession(tc.refs, tc.sess))
		})
	}
}
