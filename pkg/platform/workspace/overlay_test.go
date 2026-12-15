package workspace

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/x/boundedname"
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

	// A pinned literal, not a self-comparison: a retried cut (in this process
	// or after an operator restart) must find the Job an earlier attempt
	// created, so any change to the shortening scheme has to show up here.
	assert.Equal(t, "ws-overlay-demo-session-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-944966d9",
		OverlayCutJobName(PVCRef{Name: "demo-session-" + strings.Repeat("a", 36) + "-workspace"}),
		"the shortened name for a 70-byte input is stable")
}

// A PVC's name may hold dots, and a cut that lands right after one would leave
// ".-<hash>", which no Job may be named. The destination of a session admitted
// before session names were held to a DNS label can be such a name.
func TestOverlayCutJobName_CutLandingOnADotIsStillAJobName(t *testing.T) {
	// "ws-overlay-" plus 43 bytes is the 54 kept, so the dot is the last of them.
	dst := PVCRef{Name: strings.Repeat("a", 42) + ".demo-session-workspace"}

	got := OverlayCutJobName(dst)

	assert.Empty(t, validation.IsDNS1123Label(got), "%q must be a valid Job name", got)
	assert.Equal(t, "ws-overlay-"+strings.Repeat("a", 42)+"-bfca9eaf", got)
}

// boundedJobName names the snapshot, restore and GC Jobs, which are found
// again by recomputing the name, so what it returns for a given input can
// never change. It is boundedname.Shorten's scheme in every case but one, and
// the rows say which: Shorten collapses a run of dashes in the prefix it keeps
// and this does not, so a Job already created for such a name keeps it.
func TestBoundedJobName(t *testing.T) {
	const uid = "0f8fad5b-d9cb-469f-a165-70867728950e"
	cases := []struct {
		name        string
		in          string
		want        string
		sameAsBound bool // boundedname.Shorten gives the same answer
	}{
		{
			name: "fits: unchanged",
			in:   "snap-" + uid + "-000003-001",
			want: "snap-" + uid + "-000003-001", sameAsBound: true,
		},
		{
			name: "exactly 63 bytes: unchanged",
			in:   "snap-" + uid + "-" + strings.Repeat("a", 21),
			want: "snap-" + uid + "-" + strings.Repeat("a", 21), sameAsBound: true,
		},
		{
			name: "snapshot of a fork: prefix plus hash",
			in:   "snap-" + uid + "-adhoc-demo-agent-0123abcd-fk4d5e6f-000",
			want: "snap-" + uid + "-adhoc-demo-a-44fd7af7", sameAsBound: true,
		},
		{
			name: "restore of a fork: prefix plus hash",
			in:   "rest-" + uid + "-adhoc-demo-agent-0123abcd-fk4d5e6f-000-demo-agent-0123abcd-fk4d5e6f-workspace",
			want: "rest-" + uid + "-adhoc-demo-a-246b1003", sameAsBound: true,
		},
		{
			name: "GC of a fork: prefix plus hash",
			in:   "gc-" + uid + "-adhoc-demo-agent-0123abcd-fk4d5e6f-extra-long-000",
			want: "gc-" + uid + "-adhoc-demo-age-f64d02b8", sameAsBound: true,
		},
		{
			name: "cut leaving a trailing dash: trimmed",
			in:   "snap-" + uid + "-adhoc-demoo-agent-0123abcd-000",
			want: "snap-" + uid + "-adhoc-demoo-35e83ff4", sameAsBound: true,
		},
		{
			name: "fork of a session with a dash run in its name: the run is KEPT, where boundedname would collapse it",
			in:   "snap-" + uid + "-adhoc-qa--bot-0123abcd-fk4d5e6f-000",
			want: "snap-" + uid + "-adhoc-qa--bo-eb05b8ac",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := boundedJobName(tc.in)

			assert.Equal(t, tc.want, got)
			assert.LessOrEqual(t, len(got), validation.LabelValueMaxLength)
			assert.Empty(t, validation.IsDNS1123Subdomain(got), "%q must be a valid Job name", got)
			shortened := boundedname.Shorten(tc.in, validation.LabelValueMaxLength)
			if tc.sameAsBound {
				assert.Equal(t, shortened, got, "the two schemes must agree here, or one of them has drifted")
			} else {
				assert.NotEqual(t, shortened, got,
					"if these now agree, boundedJobName was changed and Jobs already created under this name are orphaned")
			}
		})
	}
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
