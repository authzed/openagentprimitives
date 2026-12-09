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

// Three parties name a session's reconcile Jobs: the runner creates them, the
// session's Role pins the runner's get and delete to them, and this webhook
// admits a runner's Job only under them. Each side is driven for real here
// (the tool's own Execute, BuildRunnerRBAC, Handle) rather than compared
// through the naming function, so a side that goes back to building the name
// itself fails this test for exactly the sessions whose names need shortening.
func TestRunnerJobNameIsTheOneTheRoleAndWebhookAccept(t *testing.T) {
	const (
		namespace = "team"
		locator   = "https://example.com/repo.git"
		revision  = "main"
		image     = "alpine/git:2.47"
		jobSA     = "ap-snapshotter"
	)
	cases := []struct {
		name        string
		sessionName string
	}{
		{name: "short session name: the Job the runner creates is admitted and pinned", sessionName: "demo-session"},
		{name: "54-byte session name, the longest whose apply Job fits unshortened: admitted and pinned", sessionName: strings.Repeat("a", 54)},
		{name: "55-byte session name, apply Job shortened and sync Job not: admitted and pinned", sessionName: strings.Repeat("a", 55)},
		{name: "56-byte session name, both Jobs shortened: admitted and pinned", sessionName: strings.Repeat("a", 56)},
		{name: "63-byte session name, the longest a session may have: admitted and pinned", sessionName: strings.Repeat("a-", 31) + "z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := runtime.NewScheme()
			require.NoError(t, v1.AddToScheme(s))
			require.NoError(t, batchv1.AddToScheme(s))

			session := &v1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{Name: tc.sessionName, Namespace: namespace, UID: types.UID("uid1")},
				Spec:       v1.AgentSessionSpec{Class: "demo-class"},
			}
			session.Status.ResolvedWorkspaceSource = &v1.ResolvedWorkspaceSource{
				Kind: "git", Locator: locator, Revision: revision, OverlayCut: true,
				ReconcileImage: image, ReconcileServiceAccount: jobSA,
			}
			class := &v1.AgentClass{
				ObjectMeta: metav1.ObjectMeta{Name: "demo-class", Namespace: namespace},
				Spec: v1.AgentClassSpec{
					SystemPrompt:    v1.PromptSource{Inline: "you are an agent"},
					WorkspaceSource: &v1.AgentClassWorkspaceSourceRef{Ref: "demo-source"},
				},
			}

			// The runner's client: every Job it creates is recorded as sent,
			// and stored already succeeded so the tool's poll returns at once.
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
				Namespace: namespace, Name: tc.sessionName, AgentSessionUID: session.UID, K8sClient: runnerClient,
			}
			overlayPVC := podspec.WorkspaceClaimName(session)
			tools := []tool.Tool{
				meta.NewSyncWorkspace("git", locator, revision, "/workspace", overlayPVC, image, jobSA),
				meta.NewApplyWorkspace("git", locator, revision, "/workspace", overlayPVC,
					v1.PassthroughCredentialSecretName(tc.sessionName), image, jobSA),
			}
			for _, tl := range tools {
				res, err := tl.Execute(context.Background(), nil, sessCtx)
				require.NoError(t, err, "%s must not return a Go error", tl.Name())
				require.False(t, res.IsError, "%s: %s", tl.Name(), res.Content)
			}
			require.Len(t, created, 2, "one Job each for sync_workspace and apply_workspace")

			sa, role, _, _, _ := agentsession.BuildRunnerRBAC(session, class, "tok", nil, nil, "", "", "", "", "", "", nil)
			var pinned []string
			for _, rule := range role.Rules {
				if len(rule.APIGroups) == 1 && rule.APIGroups[0] == "batch" && len(rule.ResourceNames) > 0 {
					pinned = append(pinned, rule.ResourceNames...)
				}
			}

			w := New(fake.NewClientBuilder().WithScheme(s).WithObjects(session).Build(), admission.NewDecoder(s))
			runner := "system:serviceaccount:" + namespace + ":" + sa.Name
			var names []string
			for _, job := range created {
				names = append(names, job.Name)
				assert.Empty(t, validation.IsDNS1123Subdomain(job.Name), "Job %q must be a valid Job name", job.Name)
				assert.LessOrEqual(t, len(job.Name), validation.LabelValueMaxLength,
					"Job %q must fit the label the Job controller stamps on its pods", job.Name)

				raw, err := json.Marshal(job)
				require.NoError(t, err)
				resp := w.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: admissionv1.Create, Namespace: namespace,
					UserInfo: authenticationv1.UserInfo{Username: runner},
					Object:   runtime.RawExtension{Raw: raw},
				}})
				assert.True(t, resp.Allowed, "the webhook must admit the runner's own Job %q: %v", job.Name, resp.Result)
			}
			assert.ElementsMatch(t, names, pinned,
				"the Role must pin get and delete to exactly the names the runner creates")
		})
	}
}

// A runner may create only its own two Jobs. Once a long session name is
// shortened, the bare concatenation is no longer one of them, and neither is
// another session's shortened name.
func TestLongSessionNameAdmitsOnlyItsOwnBoundedJobNames(t *testing.T) {
	const namespace = "team"
	sessionName := strings.Repeat("a", 59) + "-one"
	s := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(s))
	require.NoError(t, batchv1.AddToScheme(s))
	session := &v1.AgentSession{ObjectMeta: metav1.ObjectMeta{Name: sessionName, Namespace: namespace, UID: types.UID("uid1")}}
	session.Status.ResolvedWorkspaceSource = &v1.ResolvedWorkspaceSource{
		Kind: "git", Locator: "https://example.com/repo.git", Revision: "main", OverlayCut: true,
	}
	w := New(fake.NewClientBuilder().WithScheme(s).WithObjects(session).Build(), admission.NewDecoder(s))

	cases := []struct {
		name    string
		jobName string
	}{
		{name: "unbounded sync concatenation: denied", jobName: "ws-sync-" + sessionName},
		{name: "unbounded apply concatenation: denied", jobName: "ws-apply-" + sessionName},
		{name: "bare truncation without the hash: denied", jobName: ("ws-sync-" + sessionName)[:63]},
		{name: "sibling session sharing the kept prefix: denied", jobName: "ws-sync-" + strings.Repeat("a", 46) + "-00000000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: tc.jobName, Namespace: namespace}})
			require.NoError(t, err)
			resp := w.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Create, Namespace: namespace,
				UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:" + namespace + ":" + sessionName + "-runner-sa"},
				Object:   runtime.RawExtension{Raw: raw},
			}})
			require.False(t, resp.Allowed)
			assert.Contains(t, resp.Result.Message, "only its own workspace reconcile Jobs")
		})
	}
}
