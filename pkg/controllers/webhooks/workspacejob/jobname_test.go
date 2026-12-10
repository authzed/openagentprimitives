package workspacejob

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	"github.com/authzed/openagentprimitives/pkg/agent/tool/meta"
	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/platform/podspec"
	_ "github.com/authzed/openagentprimitives/pkg/platform/workspacekinds/git"
)

const (
	fixtureNamespace = "team"
	fixtureLocator   = "https://example.com/repo.git"
	fixtureRevision  = "main"
	fixtureImage     = "alpine/git:2.47"
	fixtureJobSA     = "ap-snapshotter"
)

// workspaceFixture is a session bound to a ready git workspace source, the
// AgentClass that binds it, and a scheme that knows both and Jobs.
func workspaceFixture(t *testing.T, sessionName string) (*runtime.Scheme, *v1.AgentSession, *v1.AgentClass) {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(s))
	require.NoError(t, batchv1.AddToScheme(s))
	session := &v1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: sessionName, Namespace: fixtureNamespace, UID: types.UID("uid1")},
		Spec:       v1.AgentSessionSpec{Class: "demo-class"},
	}
	session.Status.ResolvedWorkspaceSource = &v1.ResolvedWorkspaceSource{
		Kind: "git", Locator: fixtureLocator, Revision: fixtureRevision, OverlayCut: true,
		ReconcileImage: fixtureImage, ReconcileServiceAccount: fixtureJobSA,
	}
	class := &v1.AgentClass{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-class", Namespace: fixtureNamespace},
		Spec: v1.AgentClassSpec{
			SystemPrompt:    v1.PromptSource{Inline: "you are an agent"},
			WorkspaceSource: &v1.AgentClassWorkspaceSourceRef{Ref: "demo-source"},
		},
	}
	return s, session, class
}

// runWorkspaceTools runs the runner's real sync_workspace and apply_workspace
// tools for session and returns each tool's result and every Job they sent to
// the API server. Created Jobs are stored already succeeded so the tools' poll
// returns at once.
func runWorkspaceTools(t *testing.T, s *runtime.Scheme, session *v1.AgentSession) ([]tool.Result, []*batchv1.Job) {
	t.Helper()
	var created []*batchv1.Job
	runnerClient := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if job, ok := obj.(*batchv1.Job); ok {
				created = append(created, job.DeepCopy())
				job.Status.Succeeded = 1
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	sessCtx := &tool.SessionContext{
		Namespace: session.Namespace, Name: session.Name, AgentSessionUID: session.UID, K8sClient: runnerClient,
	}
	overlayPVC := podspec.WorkspaceClaimName(session)
	tools := []tool.Tool{
		meta.NewSyncWorkspace("git", fixtureLocator, fixtureRevision, "/workspace", overlayPVC, fixtureImage, fixtureJobSA),
		meta.NewApplyWorkspace("git", fixtureLocator, fixtureRevision, "/workspace", overlayPVC,
			v1.PassthroughCredentialSecretName(session.Name), fixtureImage, fixtureJobSA),
	}
	var results []tool.Result
	for _, tl := range tools {
		res, err := tl.Execute(context.Background(), nil, sessCtx)
		require.NoError(t, err, "%s must not return a Go error", tl.Name())
		results = append(results, res)
	}
	return results, created
}

// jobRules returns the batch/jobs rules of the session's Role, split into the
// ones that pin resourceNames and the ones that grant get or delete without a
// pin (which would reach every Job in the namespace).
func jobRules(t *testing.T, session *v1.AgentSession, class *v1.AgentClass) (pinned []string, unpinnedGetDelete bool, runnerUser string) {
	t.Helper()
	sa, role, _, _, _ := agentsession.BuildRunnerRBAC(session, class, "tok", nil, nil, "", "", "", "", "", "", nil)
	for _, rule := range role.Rules {
		if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "batch" {
			continue
		}
		if len(rule.ResourceNames) > 0 {
			pinned = append(pinned, rule.ResourceNames...)
			continue
		}
		for _, verb := range rule.Verbs {
			if verb == "get" || verb == "delete" {
				unpinnedGetDelete = true
			}
		}
	}
	return pinned, unpinnedGetDelete, "system:serviceaccount:" + session.Namespace + ":" + sa.Name
}

func admit(t *testing.T, w *Webhook, username string, job *batchv1.Job) admission.Response {
	t.Helper()
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	return w.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create, Namespace: job.Namespace,
		UserInfo: authenticationv1.UserInfo{Username: username},
		Object:   runtime.RawExtension{Raw: raw},
	}})
}

// Three parties name a session's reconcile Jobs: the runner creates them, the
// session's Role pins the runner's get and delete to them, and this webhook
// admits a runner's Job only under them. Each side is driven for real here
// (the tool's own Execute, BuildRunnerRBAC, Handle) rather than compared
// through the naming function, so a side that goes back to building the name
// itself fails this test.
func TestRunnerJobNameIsTheOneTheRoleAndWebhookAccept(t *testing.T) {
	cases := []struct {
		name        string
		sessionName string
	}{
		{name: "short session name: the Job the runner creates is admitted and pinned", sessionName: "demo-session"},
		{name: "45-byte session name: admitted and pinned", sessionName: strings.Repeat("a", 45)},
		{
			name:        "54-byte session name, the longest a new session may have: admitted and pinned",
			sessionName: strings.Repeat("a-", v1.AgentSessionNameMaxLength/2-1) + "az",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.LessOrEqual(t, len(tc.sessionName), v1.AgentSessionNameMaxLength)
			s, session, class := workspaceFixture(t, tc.sessionName)

			results, created := runWorkspaceTools(t, s, session)
			for _, res := range results {
				require.False(t, res.IsError, "%s", res.Content)
			}
			require.Len(t, created, 2, "one Job each for sync_workspace and apply_workspace")

			pinned, unpinned, runner := jobRules(t, session, class)
			assert.False(t, unpinned, "get and delete must never be granted unpinned")

			w := New(fake.NewClientBuilder().WithScheme(s).WithObjects(session).Build(), admission.NewDecoder(s))
			var names []string
			for _, job := range created {
				names = append(names, job.Name)
				assert.Empty(t, validation.IsDNS1123Subdomain(job.Name), "Job %q must be a valid Job name", job.Name)
				assert.LessOrEqual(t, len(job.Name), validation.LabelValueMaxLength,
					"Job %q must fit the label the Job controller stamps on its pods", job.Name)
				resp := admit(t, w, runner, job)
				assert.True(t, resp.Allowed, "the webhook must admit the runner's own Job %q: %v", job.Name, resp.Result)
			}
			assert.ElementsMatch(t, []string{"ws-sync-" + tc.sessionName, "ws-apply-" + tc.sessionName}, names,
				"the Job names are the plain concatenation, unchanged from before")
			assert.ElementsMatch(t, names, pinned,
				"the Role must pin get and delete to exactly the names the runner creates")
		})
	}
}

// A session named past the limit (created while it was 63) keeps each Job
// only while the plain name still fits: sync up to a 55-byte session, apply up
// to 54. A Job it has works exactly as before, end to end. A Job it lacks
// fails the tool with a message stating that Job's limit and creates nothing,
// is not pinned in its Role, and is admitted by the webhook under no name:
// neither the plain concatenation it used to try, nor the name of the shorter
// session its shortened name once equalled.
func TestLegacyLongSessionKeepsOnlyTheWorkspaceJobsThatFit(t *testing.T) {
	cases := []struct {
		name        string
		sessionName string
		syncWorks   bool
		denied      []string
	}{
		{
			name:        "55-byte session: sync works end to end; apply refuses, is not pinned, and its names are denied",
			sessionName: strings.Repeat("a", 55),
			syncWorks:   true,
			denied: []string{
				"ws-apply-" + strings.Repeat("a", 55),
				// The plain apply Job of the 54-byte session the shortened name
				// collided with; that session is allowed, its Job is its own.
				"ws-apply-" + strings.Repeat("a", 45) + "-18ba463b",
			},
		},
		{
			name:        "56-byte session: both refuse, nothing pinned, the old shortened sync name denied",
			sessionName: strings.Repeat("a", 56),
			denied: []string{
				"ws-sync-" + strings.Repeat("a", 46) + "-b5ee638b",
				"ws-sync-" + strings.Repeat("a", 55),
			},
		},
		{
			name:        "63-byte session, the old limit: both refuse, nothing pinned, plain names denied",
			sessionName: strings.Repeat("a", 60) + "-zz",
			denied:      []string{"ws-sync-" + strings.Repeat("a", 60) + "-zz", ("ws-apply-" + strings.Repeat("a", 60) + "-zz")[:63]},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, session, class := workspaceFixture(t, tc.sessionName)

			results, created := runWorkspaceTools(t, s, session) // [sync, apply]
			require.Len(t, results, 2)
			if tc.syncWorks {
				assert.False(t, results[0].IsError, "sync_workspace must still work: %s", results[0].Content)
				require.Len(t, created, 1, "only the sync Job is created")
				assert.Equal(t, "ws-sync-"+tc.sessionName, created[0].Name, "under its plain name, as before")
			} else {
				assert.True(t, results[0].IsError, "sync_workspace must fail: %s", results[0].Content)
				assert.Contains(t, results[0].Content, "at most 55", "the failure must state the sync Job's limit")
				assert.Empty(t, created, "no Job may be created under a name the Role and webhook do not hold")
			}
			assert.True(t, results[1].IsError, "apply_workspace must fail: %s", results[1].Content)
			assert.Contains(t, results[1].Content, "at most 54", "the failure must state the apply Job's limit")

			pinned, unpinned, runner := jobRules(t, session, class)
			assert.False(t, unpinned, "an unpinned get/delete would reach every Job in the namespace")
			w := New(fake.NewClientBuilder().WithScheme(s).WithObjects(session).Build(), admission.NewDecoder(s))
			if tc.syncWorks {
				assert.Equal(t, []string{"ws-sync-" + tc.sessionName}, pinned, "only the Job that exists is pinned")
				resp := admit(t, w, runner, created[0])
				assert.True(t, resp.Allowed, "the webhook must admit the runner's own sync Job: %v", resp.Result)
			} else {
				assert.Empty(t, pinned, "there is no Job name to pin")
			}
			for _, name := range tc.denied {
				resp := admit(t, w, runner, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fixtureNamespace}})
				assert.False(t, resp.Allowed, "Job %q must be denied", name)
				assert.Contains(t, resp.Result.Message, "at most 54", "the denial must say why apply has no Job")
			}
		})
	}
}
