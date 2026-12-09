package workspace

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/workspacekinds"
)

// reconcileJobNames are the two reconcile Job names, each beside the bare
// concatenation it was before it was bounded.
var reconcileJobNames = []struct {
	name   string
	fn     func(string) string
	prefix string
}{
	{name: "sync", fn: SyncJobName, prefix: "ws-sync-"},
	{name: "apply", fn: ApplyJobName, prefix: "ws-apply-"},
}

func TestReconcileJobNames_NeverExceedAJobNameAtAnySessionNameLength(t *testing.T) {
	// The guarantee itself, rather than a sample of it: whatever a session is
	// named, both of its reconcile Jobs can be created. Swept over every
	// length a session name may have, in the shapes that move where the cut
	// lands. A dot cannot be in a session created today, but one admitted
	// before that rule keeps its name, so dotted names are swept as well.
	sessionNameOf := func(unit string, n int) string {
		s := strings.Repeat(unit, n/len(unit)+1)[:n]
		return s[:n-1] + "z" // a session name ends alphanumeric
	}
	for _, jn := range reconcileJobNames {
		t.Run(jn.name, func(t *testing.T) {
			for _, unit := range []string{"a", "a-", "a--", "a.", "ab.c-"} {
				for n := 1; n <= spiceboxv1alpha1.AgentSessionNameMaxLength; n++ {
					session := sessionNameOf(unit, n)
					require.Empty(t, validation.IsDNS1123Subdomain(session), "fixture %q must be a valid object name", session)
					old := jn.prefix + session

					got := jn.fn(session)

					assert.LessOrEqual(t, len(got), validation.LabelValueMaxLength, "Job %q for a %d-byte session name", got, n)
					assert.Empty(t, validation.IsDNS1123Subdomain(got), "Job %q for session %q must be a valid Job name", got, session)
					assert.Equal(t, got, jn.fn(session), "must be a pure function of the session name")
					if len(old) <= validation.LabelValueMaxLength {
						// Every Job that could be created before keeps its name.
						assert.Equal(t, old, got, "a name that already fit must not change")
						continue
					}
					assert.Empty(t, validation.IsDNS1123Label(got), "shortened Job %q for session %q must be a DNS label", got, session)
					assert.True(t, strings.HasPrefix(got, jn.prefix), "shortened Job %q must still say which Job it is", got)
				}
			}
		})
	}
}

func TestReconcileJobNames_Boundaries(t *testing.T) {
	cases := []struct {
		name    string
		fn      func(string) string
		session string
		want    string
	}{
		{
			name: "sync, short session name: the bare concatenation", fn: SyncJobName,
			session: "demo-session", want: "ws-sync-demo-session",
		},
		{
			name: "apply, short session name: the bare concatenation", fn: ApplyJobName,
			session: "demo-session", want: "ws-apply-demo-session",
		},
		{
			name: "sync, 55-byte session name is exactly 63: unchanged", fn: SyncJobName,
			session: strings.Repeat("a", 55), want: "ws-sync-" + strings.Repeat("a", 55),
		},
		{
			name: "apply, 54-byte session name is exactly 63: unchanged", fn: ApplyJobName,
			session: strings.Repeat("a", 54), want: "ws-apply-" + strings.Repeat("a", 54),
		},
		{
			// Pinned: the runner finds its Job again by recomputing this name,
			// and the Role and webhook match on it, so it must not drift.
			name: "sync, 56-byte session name is one over: prefix plus hash", fn: SyncJobName,
			session: strings.Repeat("a", 56), want: "ws-sync-" + strings.Repeat("a", 46) + "-b5ee638b",
		},
		{
			name: "apply, 55-byte session name is one over: prefix plus hash", fn: ApplyJobName,
			session: strings.Repeat("a", 55), want: "ws-apply-" + strings.Repeat("a", 45) + "-18ba463b",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.fn(tc.session))
		})
	}
}

func TestReconcileJobNames_SessionsSharingATruncatedPrefixStayDistinct(t *testing.T) {
	// Two sessions whose names differ only past the cut would otherwise share
	// a Job, and one session's sync would delete and replace the other's.
	prefix := strings.Repeat("a", 59)
	for _, jn := range reconcileJobNames {
		assert.NotEqual(t, jn.fn(prefix+"-one"), jn.fn(prefix+"-two"), jn.name)
	}
	// And a session's own two Jobs never collide with each other.
	longest := strings.Repeat("a", spiceboxv1alpha1.AgentSessionNameMaxLength)
	assert.NotEqual(t, SyncJobName(longest), ApplyJobName(longest))
}

func TestBuildReconcileJob(t *testing.T) {
	cmds := []workspacekinds.Command{{Dir: "/workspace", Env: []string{"GIT_TERMINAL_PROMPT=0"}, Argv: []string{"git", "push", "origin", "HEAD:main"}}}
	job := BuildReconcileJob(CPByPodConfig{Namespace: "team-a", Image: "alpine/git", ServiceAccount: "ap-snapshotter"},
		"ws-apply-sess1", "sess1-workspace", cmds, "WORKSPACE_GIT_TOKEN", "sess1-push-creds", "git-token", 600)

	assert.Equal(t, "team-a", job.Namespace)
	require.Len(t, job.Spec.Template.Spec.InitContainers, 1)
	ic := job.Spec.Template.Spec.InitContainers[0]
	assert.Equal(t, []string{"git"}, ic.Command)
	assert.Equal(t, []string{"push", "origin", "HEAD:main"}, ic.Args)
	assert.Equal(t, "/workspace", ic.VolumeMounts[0].MountPath)
	require.Len(t, ic.Env, 2)
	assert.Equal(t, "GIT_TERMINAL_PROMPT", ic.Env[0].Name)
	credEnv := ic.Env[1]
	assert.Equal(t, "WORKSPACE_GIT_TOKEN", credEnv.Name)
	require.NotNil(t, credEnv.ValueFrom, "cred env must be sourced from the Secret, not a literal value")
	require.NotNil(t, credEnv.ValueFrom.SecretKeyRef)
	assert.Equal(t, "sess1-push-creds", credEnv.ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "git-token", credEnv.ValueFrom.SecretKeyRef.Key)
	require.NotNil(t, credEnv.ValueFrom.SecretKeyRef.Optional)
	assert.True(t, *credEnv.ValueFrom.SecretKeyRef.Optional, "missing Secret/key must not block the pod")
	require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(600), *job.Spec.ActiveDeadlineSeconds)
	require.NotNil(t, job.Spec.TTLSecondsAfterFinished, "finished reconcile Jobs must self-clean")
	assert.Equal(t, int32(3600), *job.Spec.TTLSecondsAfterFinished)
	require.Len(t, job.Spec.Template.Spec.Volumes, 1)
	assert.Equal(t, "sess1-workspace", job.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName)

	// sync variant: no cred env var → no injected credential
	j2 := BuildReconcileJob(CPByPodConfig{Namespace: "team-a", Image: "alpine/git"}, "ws-sync-sess1", "sess1-workspace", cmds, "", "", "", 600)
	require.Len(t, j2.Spec.Template.Spec.InitContainers[0].Env, 1, "no credEnvVar -> no injected credential var")
	assert.Equal(t, "GIT_TERMINAL_PROMPT", j2.Spec.Template.Spec.InitContainers[0].Env[0].Name)
}
