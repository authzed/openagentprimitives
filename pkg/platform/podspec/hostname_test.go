package podspec_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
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

// longSessionName puts "<session>-pod" past the 63-byte hostname limit.
func longSessionName() string {
	return "subreq-" + strings.Repeat("a", 60) + "-x7k2p-child-toolbelt"
}

// Build adds nothing to the class shape for a session with no workspace and no
// mounts, EXCEPT the identity of the pod it names. Stripping that identity must
// give back exactly BuildClassSpec's output, whatever the name's length: that
// equality is what a pre-warmed sandbox is matched on, so an identity field
// applyPodIdentity gains and WithoutPodIdentity does not clear fails here.
func TestWithoutPodIdentity_LeavesExactlyTheClassShape(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sessionName string
	}{
		{name: "short pod name: nothing to strip, equal to the class spec", sessionName: "s1"},
		{name: "long pod name: hostname stripped, equal to the class spec", sessionName: longSessionName()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSession()
			s.Name = tc.sessionName
			pod, err := podspec.Build(s, baseClass())
			require.NoError(t, err)
			classSpec, err := podspec.BuildClassSpec(baseClass(), nil)
			require.NoError(t, err)

			assert.True(t, equality.Semantic.DeepEqual(podspec.WithoutPodIdentity(pod.Spec), classSpec),
				"a session adding nothing to its class must render the class shape once its pod identity is removed")
		})
	}
}

func TestWithoutPodIdentity_KeepsWhatTheSessionAddsAndTheCallersSpec(t *testing.T) {
	s := baseSession()
	s.Name = longSessionName()
	s.Spec.Workspace = spiceboxv1alpha1.WorkspaceConfig{
		Mode: spiceboxv1alpha1.WorkspaceShared, SharedClaimName: "fixture-workspace",
	}
	pod, err := podspec.Build(s, baseClass())
	require.NoError(t, err)
	classSpec, err := podspec.BuildClassSpec(baseClass(), nil)
	require.NoError(t, err)
	hostname := pod.Spec.Hostname
	require.NotEmpty(t, hostname, "fixture pod name must be over the hostname limit")

	stripped := podspec.WithoutPodIdentity(pod.Spec)

	assert.Empty(t, stripped.Hostname)
	assert.False(t, equality.Semantic.DeepEqual(stripped, classSpec),
		"the shared workspace is a real difference from the class shape and must survive")
	assert.Equal(t, hostname, pod.Spec.Hostname, "the caller's spec must not be modified")
}
