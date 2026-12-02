package podspec_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/platform/podspec"
)

func TestHostnameFor_NameThatFitsKeepsTheDefault(t *testing.T) {
	// "" leaves spec.hostname unset, so the kubelet keeps using the pod name
	// and every pod that already had a usable hostname is built as before.
	assert.Empty(t, podspec.HostnameFor("session-a-runner"))
	assert.Empty(t, podspec.HostnameFor(strings.Repeat("a", 63)), "63 bytes is the limit, not over it")
}

func TestHostnameFor_LongNameIsBoundedToADNSLabel(t *testing.T) {
	name := "subreq-chat-fixture-agent-0123abcd-x7k2p-child-sidecar-fixture-mcp"
	assert.Greater(t, len(name), 63, "fixture must be over the limit")

	got := podspec.HostnameFor(name)

	assert.Empty(t, validation.IsDNS1123Label(got), "hostname %q must be a DNS label", got)
	// Pinned: a hostname is an identity a workload may register elsewhere, so a
	// restarted pod of the same name must come back with the same one.
	assert.Equal(t, "subreq-chat-fixture-agent-0123abcd-x7k2p-child-sidecar-d9ebfc4b", got)
}

func TestHostnameFor_NamesSharingATruncatedPrefixStayDistinct(t *testing.T) {
	prefix := strings.Repeat("a", 70)

	assert.NotEqual(t, podspec.HostnameFor(prefix+"-one"), podspec.HostnameFor(prefix+"-two"))
}

func TestHostnameFor_CutNeverLeavesAnInvalidLabel(t *testing.T) {
	for _, name := range []string{
		// The cut lands on a '-', which a label may not end its prefix with
		// once the hash separator follows it.
		strings.Repeat("a", 53) + "-" + strings.Repeat("b", 20),
		// A pod name is a DNS subdomain and may carry dots; a label may not.
		"team.fixture-agent." + strings.Repeat("c", 60),
	} {
		got := podspec.HostnameFor(name)
		assert.Empty(t, validation.IsDNS1123Label(got), "hostname %q for pod %q must be a DNS label", got, name)
		assert.NotContains(t, got, "--")
	}
}

func TestBuild_LongNameGetsADNSLabelHostname(t *testing.T) {
	s := baseSession()
	s.Name = "subreq-" + strings.Repeat("a", 60) + "-x7k2p-child-toolbelt"

	pod, err := podspec.Build(s, baseClass())
	require.NoError(t, err)

	require.Greater(t, len(pod.Name), 63, "fixture pod name must be over the hostname limit")
	require.NotEmpty(t, pod.Spec.Hostname, "a pod named past 63 bytes must not leave its hostname to truncation")
	assert.Empty(t, validation.IsDNS1123Label(pod.Spec.Hostname), "hostname %q must be a DNS label", pod.Spec.Hostname)
}

func TestBuild_ShortNameLeavesHostnameToTheKubelet(t *testing.T) {
	pod, err := podspec.Build(baseSession(), baseClass())
	require.NoError(t, err)

	assert.Empty(t, pod.Spec.Hostname)
}
