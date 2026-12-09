package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// TestBrowserBootDecision pins what the boot pass does with each shape of
// resolved browser toolbox. The load-bearing row is the terminally failed one:
// without it boot waits out the whole IP poll for a pod the operator has
// already said will not start, and then fails without saying why.
func TestBrowserBootDecision(t *testing.T) {
	crashed := &spiceboxv1alpha1.SidecarPodFailure{Reason: "CrashLoopBackOff", Message: "boom"}

	cases := []struct {
		name string
		rt   spiceboxv1alpha1.ResolvedBrowserToolbox
		want browserBootAction
	}{
		{
			name: "pod Ready with an IP: synthesize",
			rt:   spiceboxv1alpha1.ResolvedBrowserToolbox{Name: "web", BrowserPodIP: "10.0.0.5"},
			want: browserBootSynthesize,
		},
		{
			name: "pod Ready with an IP and a stale PodFailure: synthesize",
			rt:   spiceboxv1alpha1.ResolvedBrowserToolbox{Name: "web", BrowserPodIP: "10.0.0.5", PodFailure: crashed},
			want: browserBootSynthesize,
		},
		{
			name: "pod still starting, no IP and no failure: poll",
			rt:   spiceboxv1alpha1.ResolvedBrowserToolbox{Name: "web"},
			want: browserBootPoll,
		},
		{
			name: "pod terminally failed, no IP: fail with the operator's record",
			rt:   spiceboxv1alpha1.ResolvedBrowserToolbox{Name: "web", PodFailure: crashed},
			want: browserBootFail,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, browserBootDecision(tc.rt))
		})
	}
}

func TestBrowserPodFailureDetail(t *testing.T) {
	assert.Equal(t, "CrashLoopBackOff: boom",
		browserPodFailureDetail(&spiceboxv1alpha1.SidecarPodFailure{Reason: "CrashLoopBackOff", Message: "boom"}))
	assert.Equal(t, "ImagePullBackOff",
		browserPodFailureDetail(&spiceboxv1alpha1.SidecarPodFailure{Reason: "ImagePullBackOff"}))
}
