package podspec_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestHostnameFor_NeverExceedsADNSLabelAtAnyPodNameLength(t *testing.T) {
	// The guarantee itself, rather than a sample of it: whatever a pod is
	// named, the hostname it boots with is at most 63 bytes. Swept over every
	// length a pod name can have, in the shapes that move where the cut lands
	// (plain, dashes, dots, dash runs).
	podNameOf := func(unit string, n int) string {
		s := strings.Repeat(unit, n/len(unit)+1)[:n]
		return s[:n-1] + "z" // a pod name ends alphanumeric
	}
	for _, unit := range []string{"a", "a-", "a.", "a--", "ab.c-"} {
		for n := 1; n <= validation.DNS1123SubdomainMaxLength; n++ {
			name := podNameOf(unit, n)
			require.Empty(t, validation.IsDNS1123Subdomain(name), "fixture %q must be a valid pod name", name)

			got := podspec.HostnameFor(name)
			if got == "" {
				// Unset: the kubelet uses the pod name, which must then fit.
				assert.LessOrEqual(t, len(name), validation.DNS1123LabelMaxLength, "pod %q is left to the kubelet", name)
				continue
			}
			assert.LessOrEqual(t, len(got), validation.DNS1123LabelMaxLength, "hostname %q for a %d-byte pod name", got, n)
			assert.Empty(t, validation.IsDNS1123Label(got), "hostname %q for pod %q must be a DNS label", got, name)
		}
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

// ApplyHostname is the one place a pod builder sets spec.hostname, and the
// label and annotation tying a shortened hostname back to its pod are stamped
// in the same step: present exactly when a hostname is set, absent otherwise,
// so a pod that never needed one is built byte-identically to before.
func TestApplyHostname(t *testing.T) {
	cases := []struct {
		name    string
		podName string
		wantSet bool
	}{
		{name: "short name: nothing set", podName: "demo-session-runner"},
		{name: "62 bytes: nothing set", podName: strings.Repeat("a", 62)},
		{name: "63 bytes, the limit: nothing set", podName: strings.Repeat("a", 63)},
		{name: "64 bytes: hostname, label and annotation", podName: strings.Repeat("a", 64), wantSet: true},
		{
			name:    "longest sandbox pod name reachable: hostname, label and annotation",
			podName: strings.Repeat("a", 63) + "-" + strings.Repeat("b", 32) + "-pod", wantSet: true,
		},
		{
			name:    "dotted long name: the label value is still valid",
			podName: "team.fixture-agent." + strings.Repeat("c", 60), wantSet: true,
		},
		{name: "longest object name: hostname, label and annotation", podName: strings.Repeat("a", 253), wantSet: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: tc.podName}}

			podspec.ApplyHostname(pod)

			if !tc.wantSet {
				assert.Empty(t, pod.Spec.Hostname)
				assert.Nil(t, pod.Labels, "an unaffected pod must gain no label")
				assert.Nil(t, pod.Annotations, "an unaffected pod must gain no annotation")
				return
			}
			assert.Equal(t, podspec.HostnameFor(tc.podName), pod.Spec.Hostname)
			assert.Equal(t, pod.Spec.Hostname, pod.Labels[spiceboxv1alpha1.LabelPodHostname],
				"the label must carry exactly the hostname the pod boots under, so it can be selected by it")
			assert.Empty(t, validation.IsValidLabelValue(pod.Labels[spiceboxv1alpha1.LabelPodHostname]))
			assert.Equal(t, tc.podName, pod.Annotations[spiceboxv1alpha1.AnnotationPodHostnameSource],
				"the annotation must carry the full pod name the hostname was derived from")
		})
	}
}

func TestApplyHostname_KeepsTheMetadataThePodAlreadyHas(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        strings.Repeat("a", 70),
		Labels:      map[string]string{"fixture/label": "kept"},
		Annotations: map[string]string{"fixture/annotation": "kept"},
	}}

	podspec.ApplyHostname(pod)

	assert.Equal(t, "kept", pod.Labels["fixture/label"])
	assert.Equal(t, "kept", pod.Annotations["fixture/annotation"])
	assert.Len(t, pod.Labels, 2)
	assert.Len(t, pod.Annotations, 2)
}

// A bundle's SpiceboxSession is named "<agent session>-<bundle>": up to 96
// bytes, past the 63 a label VALUE may have. Stamped raw, the API server
// refuses the pod and the sandbox never starts. Every label the pod carries
// must be valid at every length, and the session label must be the value its
// NetworkPolicy selects on.
func TestBuild_EveryLabelIsValidAtEverySessionNameLength(t *testing.T) {
	const bundle = "-" + "bundle-with-the-longest-name-ok"
	cases := []struct {
		name        string
		sessionName string
	}{
		{name: "short session name", sessionName: "s1"},
		{name: "62 bytes", sessionName: strings.Repeat("a", 62)},
		{name: "63 bytes, the label limit", sessionName: strings.Repeat("a", 63)},
		{name: "64 bytes", sessionName: strings.Repeat("a", 64)},
		{name: "longest reachable: a 63-byte agent session plus a 32-byte bundle", sessionName: strings.Repeat("a", 63) + bundle + "x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := baseSession()
			s.Name = tc.sessionName
			s.Spec.Class = strings.Repeat("c", len(tc.sessionName))

			pod, err := podspec.Build(s, baseClass())
			require.NoError(t, err)

			for k, v := range pod.Labels {
				assert.Empty(t, validation.IsValidLabelValue(v), "label %s=%q must be a valid label value", k, v)
			}
			assert.Equal(t, podspec.SessionLabelValue(tc.sessionName), pod.Labels[podspec.LabelSession])
			if len(tc.sessionName) <= validation.LabelValueMaxLength {
				assert.Equal(t, tc.sessionName, pod.Labels[podspec.LabelSession],
					"a name that fits is stamped as it is, exactly as before")
				assert.Equal(t, s.Spec.Class, pod.Labels[podspec.LabelClass])
			}
			require.Len(t, pod.OwnerReferences, 1)
			assert.Equal(t, tc.sessionName, pod.OwnerReferences[0].Name,
				"the owner reference carries the session's full name whatever the label had to become")
		})
	}
}

func TestBuild_LongNameCarriesTheHostnameMetadata(t *testing.T) {
	s := baseSession()
	s.Name = strings.Repeat("a", 63) + "-toolbelt"

	pod, err := podspec.Build(s, baseClass())
	require.NoError(t, err)

	require.NotEmpty(t, pod.Spec.Hostname)
	assert.Equal(t, pod.Spec.Hostname, pod.Labels[spiceboxv1alpha1.LabelPodHostname])
	assert.Equal(t, pod.Name, pod.Annotations[spiceboxv1alpha1.AnnotationPodHostnameSource])
}

func TestBuild_ShortNameCarriesNoHostnameMetadata(t *testing.T) {
	pod, err := podspec.Build(baseSession(), baseClass())
	require.NoError(t, err)

	assert.NotContains(t, pod.Labels, spiceboxv1alpha1.LabelPodHostname)
	assert.NotContains(t, pod.Annotations, spiceboxv1alpha1.AnnotationPodHostnameSource)
}
