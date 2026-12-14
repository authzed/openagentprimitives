package workspace

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/workspacekinds"
)

// reconcileJobNames are the two reconcile Job names, each beside the prefix
// its plain concatenation starts with.
var reconcileJobNames = []struct {
	name   string
	fn     func(string) (string, error)
	prefix string
}{
	{name: "sync", fn: SyncJobName, prefix: "ws-sync-"},
	{name: "apply", fn: ApplyJobName, prefix: "ws-apply-"},
}

// sessionNameOf is an n-byte name built by repeating unit, ending in an
// alphanumeric as an object name must.
func sessionNameOf(unit string, n int) string {
	s := strings.Repeat(unit, n/len(unit)+1)[:n]
	return s[:n-1] + "z"
}

// sessionNameShapes move where any cut would land: plain, dashes, dash runs,
// and dots (no new session may have one, but one admitted before that rule
// keeps its name).
var sessionNameShapes = []string{"a", "a-", "a--", "a.", "ab.c-"}

func TestReconcileJobNames_PlainConcatenationAtEveryAllowedSessionNameLength(t *testing.T) {
	// The guarantee itself, rather than a sample of it: every name a session
	// may be created with gives two Job names that are the plain
	// concatenation (so nothing that fit before is renamed) and that the API
	// server accepts.
	for _, jn := range reconcileJobNames {
		t.Run(jn.name, func(t *testing.T) {
			for _, unit := range sessionNameShapes {
				for n := 1; n <= spiceboxv1alpha1.AgentSessionNameMaxLength; n++ {
					session := sessionNameOf(unit, n)
					require.Empty(t, validation.IsDNS1123Subdomain(session), "fixture %q must be a valid object name", session)

					got, err := jn.fn(session)

					require.NoError(t, err, "a %d-byte session name is within the limit", n)
					assert.Equal(t, jn.prefix+session, got, "the Job name is always the plain concatenation")
					assert.LessOrEqual(t, len(got), validation.LabelValueMaxLength, "Job %q must fit the label its pods carry", got)
					assert.Empty(t, validation.IsDNS1123Subdomain(got), "Job %q must be a valid Job name", got)
					assert.Empty(t, validation.IsValidLabelValue(got), "Job %q is stamped on its pods as a label value", got)
				}
			}
		})
	}
}

func TestReconcileJobNames_EachPrefixHasItsOwnCutoff(t *testing.T) {
	// A session created while the limit was 63 (or before any limit) keeps its
	// name. Each Job is named only while the plain concatenation fits 63 —
	// sync up to a 55-byte session, apply up to 54 — and past that gets an
	// error that states that Job's own limit, never a made-up name the Role
	// and webhook might give some other session.
	cases := []struct {
		name     string
		fn       func(string) (string, error)
		prefix   string
		lastFits int
	}{
		{name: "sync: a 55-byte session still has its Job, 56 does not", fn: SyncJobName, prefix: "ws-sync-", lastFits: 55},
		{name: "apply: a 54-byte session still has its Job, 55 does not", fn: ApplyJobName, prefix: "ws-apply-", lastFits: 54},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fits := sessionNameOf("a", tc.lastFits)
			got, err := tc.fn(fits)
			require.NoError(t, err)
			assert.Equal(t, tc.prefix+fits, got)
			assert.Len(t, got, validation.LabelValueMaxLength, "the last length that fits is exactly 63")

			for _, n := range []int{tc.lastFits + 1, 60, 63, 253} {
				got, err := tc.fn(sessionNameOf("a", n))
				require.ErrorIs(t, err, ErrSessionNameTooLongForWorkspaceJobs, "%d-byte session name", n)
				assert.Empty(t, got)
				assert.Contains(t, err.Error(), fmt.Sprintf("at most %d", tc.lastFits), "the error must state this Job's limit")
			}
		})
	}
}

// The collision a shortened name allowed: a long session's shortened Job name
// was the plain Job name of a second, shorter session, so the Role and the
// webhook let that second session's runner delete and replace the first's Job.
// With no shortening the long session has no Job name at all, and the short
// one's (where it has one: the 55-byte sync sibling still does) is its own.
func TestReconcileJobNames_NoSessionGetsAnotherSessionsJob(t *testing.T) {
	cases := []struct {
		name      string
		fn        func(string) (string, error)
		prefix    string
		long      string
		colliding string
	}{
		{name: "sync: the 56-byte session that used to shorten onto a sibling's name is refused",
			fn: SyncJobName, prefix: "ws-sync-", long: strings.Repeat("a", 56), colliding: strings.Repeat("a", 46) + "-b5ee638b"},
		{name: "apply: the 55-byte session that used to shorten onto a sibling's name is refused",
			fn: ApplyJobName, prefix: "ws-apply-", long: strings.Repeat("a", 55), colliding: strings.Repeat("a", 45) + "-18ba463b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.fn(tc.long)
			require.ErrorIs(t, err, ErrSessionNameTooLongForWorkspaceJobs)

			got, err := tc.fn(tc.colliding)
			require.NoError(t, err, "the shorter sibling still has this Job")
			assert.Equal(t, tc.prefix+tc.colliding, got, "the shorter session's Job is its own, and no other session's")
		})
	}

	// Distinct session names give distinct Job names, and a session's sync Job
	// is never another session's apply Job ("ws-s" and "ws-a" differ at the
	// fourth byte whatever follows). Swept to the old 63-byte limit, so the
	// legacy names that still have one Job are included.
	seen := map[string]string{}
	for _, unit := range sessionNameShapes {
		for n := 1; n <= validation.LabelValueMaxLength; n++ {
			session := sessionNameOf(unit, n)
			for _, jn := range reconcileJobNames {
				got, err := jn.fn(session)
				if n > spiceboxv1alpha1.AgentSessionNameMaxLength && err != nil {
					continue // a legacy name with no Job of this kind
				}
				require.NoError(t, err)
				owner := jn.name + " of " + session
				if prev, dup := seen[got]; dup && prev != owner {
					t.Errorf("Job %q is both the %s and the %s", got, prev, owner)
				}
				seen[got] = owner
			}
		}
	}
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
