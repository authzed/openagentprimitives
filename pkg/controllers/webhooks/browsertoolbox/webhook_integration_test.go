//go:build integration

// The record against a real API server with the shipped webhook configuration
// installed and this handler serving it: who marked a site, as the API server
// authenticated them; what a forging client ends up with; a delete and
// recreate; and the server-side apply rule that a byte-identical re-apply
// writes nothing.
package browsertoolbox_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	registrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	webbrowsertoolbox "github.com/authzed/openagentprimitives/pkg/controllers/webhooks/browsertoolbox"
	"github.com/authzed/openagentprimitives/pkg/platform/manifests"
)

const (
	alice    = "alice@example.com"
	bob      = "bob@example.com"
	gitopsSA = "system:serviceaccount:gitops:application-controller"
)

// shippedConfiguration is the MutatingWebhookConfiguration from the install
// bundle, so the test runs the real matchConditions and failurePolicy.
func shippedConfiguration(t *testing.T) *registrationv1.MutatingWebhookConfiguration {
	t.Helper()
	docs, err := manifests.Split(manifests.Install)
	require.NoError(t, err)
	for _, doc := range docs {
		if doc.GetKind() == "MutatingWebhookConfiguration" && doc.GetName() == "spicebox-browsertoolbox-unattended" {
			var config registrationv1.MutatingWebhookConfiguration
			require.NoError(t, apiruntime.DefaultUnstructuredConverter.FromUnstructured(doc.Object, &config))
			return &config
		}
	}
	t.Fatal("spicebox-browsertoolbox-unattended is not in the install bundle")
	return nil
}

// startAPIServer boots an API server with the CRDs and the shipped webhook
// configuration, serves the handler, and returns a config any client is built
// from.
func startAPIServer(t *testing.T) *rest.Config {
	t.Helper()
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "..")
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(repoRoot, "config", "crds")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			MutatingWebhooks: []*registrationv1.MutatingWebhookConfiguration{shippedConfiguration(t)},
		},
	}
	cfg, err := env.Start()
	require.NoError(t, err, "start envtest")
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Logf("stop envtest: %v", err)
		}
	})

	scheme := apiruntime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	opts := env.WebhookInstallOptions
	server := webhook.NewServer(webhook.Options{Host: opts.LocalServingHost, Port: opts.LocalServingPort, CertDir: opts.LocalServingCertDir})
	server.Register(webbrowsertoolbox.Path, &admission.Webhook{Handler: webbrowsertoolbox.New(admission.NewDecoder(scheme))})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		if err := server.Start(ctx); err != nil {
			t.Logf("webhook server stopped: %v", err)
		}
	}()
	require.Eventually(t, func() bool { return server.StartedChecker()(nil) == nil }, 10*time.Second, 50*time.Millisecond,
		"the webhook server must be serving before any request is made")
	return cfg
}

// clientAs is a client whose requests the API server authenticates as user.
// system:masters lets the impersonated user write without per-test RBAC; the
// username is what admission sees.
func clientAs(t *testing.T, cfg *rest.Config, user string) client.Client {
	t.Helper()
	scheme := apiruntime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	c := rest.CopyConfig(cfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
	cl, err := client.New(c, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return cl
}

func newToolbox(name string, annotation string, sites ...v1.BrowserSite) *v1.BrowserToolbox {
	tb := &v1.BrowserToolbox{
		TypeMeta:   metav1.TypeMeta{APIVersion: "agentprimitives.authzed.com/v1alpha1", Kind: "BrowserToolbox"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1.BrowserToolboxSpec{Access: v1.BrowserAccess{
			Mode: "allowlist", Identity: "web-creds", Sites: sites,
		}},
	}
	if annotation != "" {
		tb.Annotations = map[string]string{v1.AnnotationBrowserUnattendedMarkedBy: annotation}
	}
	return tb
}

func marksOf(t *testing.T, c client.Client, name string) map[string]v1.BrowserUnattendedMark {
	t.Helper()
	var got v1.BrowserToolbox
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &got))
	marks, err := v1.ParseBrowserUnattendedMarks(got.Annotations)
	require.NoError(t, err)
	return marks
}

func TestUnattendedMarksAgainstARealAPIServer(t *testing.T) {
	cfg := startAPIServer(t)
	ctx := context.Background()
	asAlice, asBob, asGitOps := clientAs(t, cfg, alice), clientAs(t, cfg, bob), clientAs(t, cfg, gitopsSA)

	t.Run("the authenticated requester is recorded, and a forged value is not", func(t *testing.T) {
		forged := fmt.Sprintf(`{"app.example.com":{"by":%q,"kind":"user"}}`, "someone-else")
		require.NoError(t, asAlice.Create(ctx, newToolbox("forge", forged,
			v1.BrowserSite{Host: "app.example.com", Unattended: true},
			v1.BrowserSite{Host: "portal.example.com"})))
		assert.Equal(t, map[string]v1.BrowserUnattendedMark{
			"app.example.com": {By: alice, Kind: v1.UnattendedMarkedByUser},
		}, marksOf(t, asAlice, "forge"))

		// Someone else editing the record to name themselves gets the stored one back.
		var live v1.BrowserToolbox
		require.NoError(t, asBob.Get(ctx, types.NamespacedName{Namespace: "default", Name: "forge"}, &live))
		live.Annotations[v1.AnnotationBrowserUnattendedMarkedBy] = fmt.Sprintf(`{"app.example.com":{"by":%q,"kind":"user"}}`, bob)
		require.NoError(t, asBob.Update(ctx, &live))
		assert.Equal(t, alice, marksOf(t, asBob, "forge")["app.example.com"].By, "the record cannot be rewritten by a client")
	})

	t.Run("a GitOps controller is recorded as the service account it is", func(t *testing.T) {
		require.NoError(t, asGitOps.Create(ctx, newToolbox("gitops", "", v1.BrowserSite{Host: "app.example.com", Unattended: true})))
		assert.Equal(t, v1.BrowserUnattendedMark{By: gitopsSA, Kind: v1.UnattendedMarkedByServiceAccount},
			marksOf(t, asGitOps, "gitops")["app.example.com"])
	})

	t.Run("un-marking drops the record and marking again is a new event", func(t *testing.T) {
		require.NoError(t, asAlice.Create(ctx, newToolbox("remark", "", v1.BrowserSite{Host: "app.example.com", Unattended: true})))
		var live v1.BrowserToolbox
		key := types.NamespacedName{Namespace: "default", Name: "remark"}
		require.NoError(t, asBob.Get(ctx, key, &live))
		live.Spec.Access.Sites[0].Unattended = false
		require.NoError(t, asBob.Update(ctx, &live))
		assert.Empty(t, marksOf(t, asBob, "remark"), "an attended site has no record")

		require.NoError(t, asBob.Get(ctx, key, &live))
		live.Spec.Access.Sites[0].Unattended = true
		require.NoError(t, asBob.Update(ctx, &live))
		assert.Equal(t, bob, marksOf(t, asBob, "remark")["app.example.com"].By, "whoever marks it again is recorded")
	})

	t.Run("a delete and recreate records whoever recreated it", func(t *testing.T) {
		require.NoError(t, asAlice.Create(ctx, newToolbox("recreate", "", v1.BrowserSite{Host: "app.example.com", Unattended: true})))
		require.NoError(t, asAlice.Delete(ctx, newToolbox("recreate", "")))
		require.Eventually(t, func() bool {
			err := asBob.Get(ctx, types.NamespacedName{Namespace: "default", Name: "recreate"}, &v1.BrowserToolbox{})
			return apierrors.IsNotFound(err)
		}, 10*time.Second, 50*time.Millisecond)
		require.NoError(t, asBob.Create(ctx, newToolbox("recreate", "", v1.BrowserSite{Host: "app.example.com", Unattended: true})))
		assert.Equal(t, bob, marksOf(t, asBob, "recreate")["app.example.com"].By)
	})

	t.Run("a byte-identical server-side apply writes nothing", func(t *testing.T) {
		manifest := func() *v1.BrowserToolbox {
			return newToolbox("ssa", "", v1.BrowserSite{Host: "app.example.com", Unattended: true})
		}
		apply := func(c client.Client) {
			t.Helper()
			require.NoError(t, c.Patch(ctx, manifest(), client.Apply, client.FieldOwner("gitops"), client.ForceOwnership))
		}
		apply(asGitOps)
		var first v1.BrowserToolbox
		require.NoError(t, asGitOps.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ssa"}, &first))
		assert.Equal(t, gitopsSA, marksOf(t, asGitOps, "ssa")["app.example.com"].By)

		apply(asGitOps)
		apply(asGitOps)
		var after v1.BrowserToolbox
		require.NoError(t, asGitOps.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ssa"}, &after))
		assert.Equal(t, first.ResourceVersion, after.ResourceVersion,
			"re-applying the identical manifest must not write the object")
		assert.Equal(t, first.Annotations, after.Annotations)

		// Applied by someone else, the same manifest still writes nothing and
		// does not re-attribute the marking.
		apply(asBob)
		require.NoError(t, asGitOps.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ssa"}, &after))
		assert.Equal(t, gitopsSA, marksOf(t, asGitOps, "ssa")["app.example.com"].By, "re-asserting a marking is not making it")
	})

	t.Run("a toolbox with no unattended site is admitted without reaching the webhook", func(t *testing.T) {
		require.NoError(t, asAlice.Create(ctx, newToolbox("plain", "", v1.BrowserSite{Host: "app.example.com"})))
		assert.Empty(t, marksOf(t, asAlice, "plain"))
	})
}
