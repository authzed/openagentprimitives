package agentsession

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/agent/harness/apnative"
)

func TestBuildRunnerPod_LongNameGetsADNSLabelHostname(t *testing.T) {
	opts := basePodSpecOpts(t, apnative.Harness{}, "")
	opts.Session.Name = "subreq-" + strings.Repeat("a", 60) + "-x7k2p-child"

	pod, err := BuildRunnerPod(opts)
	require.NoError(t, err)

	require.Greater(t, len(pod.Name), 63, "fixture pod name must be over the hostname limit")
	require.NotEmpty(t, pod.Spec.Hostname, "a pod named past 63 bytes must not leave its hostname to truncation")
	assert.Empty(t, validation.IsDNS1123Label(pod.Spec.Hostname), "hostname %q must be a DNS label", pod.Spec.Hostname)
}

func TestBuildRunnerPod_ShortNameLeavesHostnameToTheKubelet(t *testing.T) {
	pod, err := BuildRunnerPod(basePodSpecOpts(t, apnative.Harness{}, ""))
	require.NoError(t, err)

	assert.Empty(t, pod.Spec.Hostname)
}
