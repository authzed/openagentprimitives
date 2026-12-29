//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	host "github.com/authzed/openagentprimitives/pkg/platform/desktopvm"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"testing"
	"time"
)

func adminStopCleanedCall() (*api.ToolCall, host.Record) {
	c := adminStopSyncLocalStop()
	r := host.Record{State: host.State{RevokedAt: time.Unix(10, 123), TerminatedAt: time.Unix(11, 456), CleanedAt: time.Unix(12, 789)}}
	revoked, terminated, cleaned := metav1.NewTime(time.Unix(10, 0)), metav1.NewTime(time.Unix(11, 0)), metav1.NewTime(time.Unix(12, 0))
	c.Status.Execution.RevokedAt, c.Status.Execution.TerminatedAt, c.Status.Execution.CleanupCompletedAt = &revoked, &terminated, &cleaned
	c.Status.Execution.RevocationState, c.Status.Execution.CleanupState = "acknowledged", "complete"
	for _, kind := range []string{api.ToolCallConditionExecutionRevoked, api.ToolCallConditionExecutionTerminated, api.ToolCallConditionExecutionCleanupComplete} {
		c.Status.Conditions = append(c.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, Reason: "HostConfirmed"})
	}
	return c, r
}

func TestAdminStopControllerCleanupRequiresHostConfirmedEvidence(t *testing.T) {
	c, r := adminStopCleanedCall()
	require.NoError(t, validateAdminStopControllerCleanup(c, r))
	cases := map[string]func(*api.ToolCall){
		"no execution":       func(c *api.ToolCall) { c.Status.Execution = nil },
		"missing revocation": func(c *api.ToolCall) { c.Status.Execution.RevokedAt = nil },
		"zero termination":   func(c *api.ToolCall) { c.Status.Execution.TerminatedAt = &metav1.Time{} },
		"missing cleanup":    func(c *api.ToolCall) { c.Status.Execution.CleanupCompletedAt = nil },
		"wrong timestamp":    func(c *api.ToolCall) { c.Status.Execution.CleanupCompletedAt = c.Status.Execution.TerminatedAt },
		"pending":            func(c *api.ToolCall) { c.Status.Execution.CleanupState = "pending" },
		"unacknowledged":     func(c *api.ToolCall) { c.Status.Execution.RevocationState = "pending" },
	}
	for i, kind := range []string{"revocation", "termination", "cleanup"} {
		cases[kind+" not confirmed"] = func(c *api.ToolCall) { c.Status.Conditions[i+3].Reason = "CleanupPending" }
		cases[kind+" false"] = func(c *api.ToolCall) { c.Status.Conditions[i+3].Status = metav1.ConditionFalse }
		cases[kind+" missing"] = func(c *api.ToolCall) {
			c.Status.Conditions = append(c.Status.Conditions[:i+3], c.Status.Conditions[i+4:]...)
		}
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c, r := adminStopCleanedCall()
			mutate(c)
			require.Error(t, validateAdminStopControllerCleanup(c, r))
		})
	}
}

func adminStopPolicy() (networkingv1.NetworkPolicy, api.SandboxExecutionAuthority) {
	a := api.SandboxExecutionAuthority{ObjectMeta: metav1.ObjectMeta{Namespace: "system", Name: "authority", UID: "authority-uid"}, Spec: api.SandboxExecutionAuthoritySpec{InstallationID: "installation"}}
	tcp, port := corev1.ProtocolTCP, intstr.FromInt32(5053)
	p := networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "system", Name: "authority-relay", UID: "relay-uid", Annotations: map[string]string{"oap.authzed.com/desktop-execution-installation": "installation", "oap.authzed.com/desktop-execution-policy-create": "synthetic-owned-nonce-123"}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "SandboxExecutionAuthority", Name: a.Name, UID: a.UID}}}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "spicebox-operator"}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.168.64.9/32"}}}, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}}}}}}
	return p, a
}
func TestAdminStopRetainedRelayRejectsReplacementAndBroadenedPolicy(t *testing.T) {
	p, a := adminStopPolicy()
	require.NoError(t, validateAdminStopRelay(p, p, a, "https://192.168.64.9:5053"))
	advanced := p.DeepCopy()
	advanced.ResourceVersion = "99"
	require.NoError(t, validateAdminStopRelay(p, *advanced, a, "https://192.168.64.9:5053"))
	for name, mutate := range map[string]func(*networkingv1.NetworkPolicy){
		"UID": func(p *networkingv1.NetworkPolicy) { p.UID = "replacement" },
		"nonce": func(p *networkingv1.NetworkPolicy) {
			p.Annotations["oap.authzed.com/desktop-execution-policy-create"] = "other"
		},
		"installation": func(p *networkingv1.NetworkPolicy) {
			p.Annotations["oap.authzed.com/desktop-execution-installation"] = "other"
		},
		"owner":     func(p *networkingv1.NetworkPolicy) { p.OwnerReferences[0].Name = "other" },
		"deleting":  func(p *networkingv1.NetworkPolicy) { now := metav1.Now(); p.DeletionTimestamp = &now },
		"namespace": func(p *networkingv1.NetworkPolicy) { p.Namespace = "other" },
		"selector":  func(p *networkingv1.NetworkPolicy) { p.Spec.PodSelector.MatchLabels = nil },
		"CIDR":      func(p *networkingv1.NetworkPolicy) { p.Spec.Egress[0].To[0].IPBlock.CIDR = "192.168.64.0/24" },
		"except": func(p *networkingv1.NetworkPolicy) {
			p.Spec.Egress[0].To[0].IPBlock.Except = []string{"192.168.64.9/32"}
		},
		"port": func(p *networkingv1.NetworkPolicy) { p.Spec.Egress[0].Ports = nil },
		"extra rule": func(p *networkingv1.NetworkPolicy) {
			p.Spec.Egress = append(p.Spec.Egress, networkingv1.NetworkPolicyEgressRule{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			current := p.DeepCopy()
			mutate(current)
			require.Error(t, validateAdminStopRelay(p, *current, a, "https://192.168.64.9:5053"))
			if name != "UID" {
				require.Error(t, validateAdminStopRelay(*current, *current, a, "https://192.168.64.9:5053"))
			}
		})
	}
}
func TestNativeDesktopLaunchDisablesGraphiti(t *testing.T) {
	require.Equal(t, []string{"desktop", "--acceptance-headless", "--without-graphiti", "--execution-vm", "--support-dir", "/private/fixture/support", "--resources-dir", "/private/fixture/resources"}, nativeDesktopArgs("/private/fixture/support", "/private/fixture/resources"))
}
