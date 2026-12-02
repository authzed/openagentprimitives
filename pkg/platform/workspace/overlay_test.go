package workspace

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Job's name is stamped onto its pods as a label, so it may not pass 63
// bytes, and the destination is "<session>-workspace".
func TestOverlayCutJobName_FitsAJobName(t *testing.T) {
	const fixed = len("ws-overlay-") + len("-workspace")
	cases := []struct {
		name        string
		sessionName string
		wantRaw     bool
	}{
		{name: "short session: the plain name", sessionName: "sess1", wantRaw: true},
		{name: "job name of 62 bytes: the plain name", sessionName: strings.Repeat("a", 62-fixed), wantRaw: true},
		{name: "job name of exactly 63 bytes: the plain name", sessionName: strings.Repeat("a", 63-fixed), wantRaw: true},
		{name: "job name of 64 bytes: bounded", sessionName: strings.Repeat("a", 64-fixed)},
		{name: "longest session name: bounded", sessionName: strings.Repeat("a", 63)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := PVCRef{Namespace: "team-a", Name: tc.sessionName + "-workspace"}

			got := OverlayCutJobName(dst)

			assert.LessOrEqual(t, len(got), 63)
			assert.Equal(t, got, OverlayCutJobName(dst), "must be a pure function of the destination")
			if tc.wantRaw {
				assert.Equal(t, "ws-overlay-"+dst.Name, got)
			}
		})
	}
	assert.NotEqual(t,
		OverlayCutJobName(PVCRef{Name: strings.Repeat("a", 60) + "-one-workspace"}),
		OverlayCutJobName(PVCRef{Name: strings.Repeat("a", 60) + "-two-workspace"}),
		"sessions sharing a long prefix must not share a Job")
}

func TestBuildOverlayCutJob(t *testing.T) {
	job := BuildOverlayCutJob(
		CPByPodConfig{Image: "busybox:1.36", ServiceAccount: "ap-snapshotter"},
		PVCRef{Namespace: "team-a", Name: "ws-base-demo-source"},
		PVCRef{Namespace: "team-a", Name: "sess1-workspace"},
		"tree",
	)
	assert.Equal(t, "team-a", job.Namespace)
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	c := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, []string{"sh"}, c.Command)
	require.Len(t, c.Args, 2)
	// reflink the checkout subtree (base/tree) into the session workspace root
	assert.Contains(t, c.Args[1], "cp -a --reflink=auto /base/tree/. /dst/")
	// base mounted read-only, dst read-write
	var baseRO, dstRW bool
	for _, m := range c.VolumeMounts {
		if m.MountPath == "/base" && m.ReadOnly {
			baseRO = true
		}
		if m.MountPath == "/dst" && !m.ReadOnly {
			dstRW = true
		}
	}
	assert.True(t, baseRO, "base mounted read-only")
	assert.True(t, dstRW, "dst mounted read-write")
	// correct claim names
	names := map[string]string{}
	for _, v := range job.Spec.Template.Spec.Volumes {
		names[v.Name] = v.PersistentVolumeClaim.ClaimName
	}
	assert.Equal(t, "ws-base-demo-source", names["base"])
	assert.Equal(t, "sess1-workspace", names["dst"])
	assert.False(t, strings.Contains(c.Args[1], ".."), "no traversal in the cp command")
	require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
	assert.Greater(t, *job.Spec.ActiveDeadlineSeconds, int64(0))
}
