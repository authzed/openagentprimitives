package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/channels/channelinteractions/categories"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/memory/inmem"
	"github.com/authzed/openagentprimitives/pkg/memory/kinds/parkedprompt"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"
	"github.com/authzed/openagentprimitives/pkg/platform/identity"
	"github.com/authzed/openagentprimitives/pkg/web/webui/interactionscreenshot"
)

var shotSess = channelevents.SessionRef{Namespace: "ns", Name: "s"}

const shotReq = "req-shot-1"

func screenshotRender(name string, owner types.UID, requestRef string) *spiceboxv1alpha1.ArtifactRender {
	cr := artifacts.NewInteractionScreenshotRender(shotSess.Namespace, shotSess.Name, owner, requestRef, "artifact-"+name,
		"mem://"+artifacts.InteractionScreenshotKey(shotSess.Namespace, shotSess.Name, name))
	cr.Name = name
	return cr
}

func TestArtifactViewDeps_Screenshot_FindsOnlyThisRequestsRenderOfTheLiveSession(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))
	live := &spiceboxv1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s", UID: "uid-live"}}

	var fetched []string
	opSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched = append(fetched, r.URL.Path)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNG-BYTES"))
	}))
	t.Cleanup(opSrv.Close)

	cases := []struct {
		name      string
		objects   []runtime.Object
		wantOK    bool
		wantErr   bool
		wantFetch string
	}{
		{name: "this request's render, owned by the live session: served",
			objects:   []runtime.Object{live, screenshotRender("ar-good", "uid-live", shotReq), screenshotRender("ar-other", "uid-live", "req-other")},
			wantOK:    true,
			wantFetch: "/artifact/ns/s/ar-good/output"},
		{name: "render left by an earlier session of the same name: not found",
			objects: []runtime.Object{live, screenshotRender("ar-stale", "uid-old", shotReq)}},
		{name: "session gone: not found",
			objects: []runtime.Object{screenshotRender("ar-good", "uid-live", shotReq)}},
		{name: "a render holding inline bytes (not recorded by the operator's route): not served",
			objects: []runtime.Object{live, func() runtime.Object {
				cr := screenshotRender("ar-inline", "uid-live", shotReq)
				cr.Spec.PayloadRef = ""
				cr.Spec.Payload = []byte("\x89PNG")
				return cr
			}()}},
		{name: "a render pointing outside this session's screenshot prefix: not served",
			objects: []runtime.Object{live, func() runtime.Object {
				cr := screenshotRender("ar-elsewhere", "uid-live", shotReq)
				cr.Spec.PayloadRef = "mem://ns/s/inbound-asset/x/page.png"
				return cr
			}()}},
		{name: "two renders for one request: refused, not guessed between",
			objects: []runtime.Object{live, screenshotRender("ar-a", "uid-live", shotReq), screenshotRender("ar-b", "uid-live", shotReq)},
			wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fetched = nil
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.objects...).Build()
			d := &artifactViewDeps{webdDeps: &webdDeps{k8s: c}, operatorURL: opSrv.URL, token: "tok"}
			png, ok, err := d.Screenshot(context.Background(), shotSess, shotReq)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Empty(t, fetched)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, "PNG-BYTES", string(png))
				assert.Equal(t, []string{tc.wantFetch}, fetched)
			} else {
				assert.Empty(t, fetched, "nothing is fetched for a render that does not qualify")
			}
		})
	}
}

func TestArtifactViewDeps_Request_ReadsTheParkedRecordIncludingResolved(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	mem := memory.NewLocal(inmem.NewBackend())
	scope := memory.Scope{Kind: "session", ID: "ns/s"}
	pl := channelevents.InteractionRequestPayload{
		AgentSessionRef: shotSess, Category: categories.PlanPhase, RequestRef: shotReq, Lead: "Approve?",
		Audience:      channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
		ScreenshotURL: channelevents.InteractionScreenshotURL("https://webd.example", shotSess, shotReq),
	}
	raw, err := json.Marshal(pl)
	require.NoError(t, err)
	env, err := json.Marshal(channelevents.Envelope{Kind: channelevents.KindInteractionRequest, Payload: raw})
	require.NoError(t, err)
	require.NoError(t, parkedprompt.Note(ctx, mem, scope, parkedprompt.Content{RequestRef: shotReq, Category: pl.Category, Envelope: env}))

	d := &artifactViewDeps{mem: mem}
	got, ok, err := d.Request(ctx, shotSess, shotReq)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, pl.ScreenshotURL, got.Payload.ScreenshotURL)
	assert.False(t, got.Resolved)

	require.NoError(t, parkedprompt.Resolve(ctx, mem, scope, shotReq))
	got, ok, err = d.Request(ctx, shotSess, shotReq)
	require.NoError(t, err)
	require.True(t, ok, "a resolved request keeps its record while the session is retained")
	assert.True(t, got.Resolved)

	_, ok, err = d.Request(ctx, shotSess, "req-never")
	require.NoError(t, err)
	assert.False(t, ok)
}

// fakeSpdb answers the SpiceDB questions standing asks.
type fakeSpdb struct {
	approve, interact map[string]bool
	err               error
}

func (f fakeSpdb) CheckApprove(_ context.Context, _, _ string, id identity.CanonicalUserID, _ bool) (bool, error) {
	return f.approve[id.String()], f.err
}

func (f fakeSpdb) CheckOwnerOnResource(context.Context, string, string, identity.CanonicalUserID, bool) (bool, error) {
	return false, f.err
}

func (f fakeSpdb) CheckOnResource(context.Context, string, string, string, identity.CanonicalUserID, bool) (bool, error) {
	return false, f.err
}

func (f fakeSpdb) CheckInteract(_ context.Context, _, _ string, id identity.CanonicalUserID, _ bool) (bool, error) {
	return f.interact[id.String()], f.err
}

func TestScreenshotStanding_IsTheDecisionPipesRule(t *testing.T) {
	req := interactionscreenshot.Request{Payload: channelevents.InteractionRequestPayload{
		AgentSessionRef: shotSess, Category: categories.PlanPhase, RequestRef: shotReq,
		Audience: channelevents.InteractionAudience{Scope: channelevents.AudienceApprovers},
	}}
	spdb := fakeSpdb{approve: map[string]bool{"approver@example.com": true}, interact: map[string]bool{"participant@example.com": true}}

	refusal, err := screenshotStanding(context.Background(), spdb, shotSess, req, "user:approver@example.com")
	require.NoError(t, err)
	assert.Empty(t, refusal, "an approver of the session may decide a plan_phase request")

	refusal, err = screenshotStanding(context.Background(), spdb, shotSess, req, "user:participant@example.com")
	require.NoError(t, err)
	assert.Equal(t, "you are not authorized to decide this request", refusal,
		"the same refusal the decision pipe gives the same person")

	_, err = screenshotStanding(context.Background(), fakeSpdb{err: errors.New("unavailable")}, shotSess, req, "user:approver@example.com")
	assert.Error(t, err, "a check that cannot be answered is an error, which the route refuses")

	_, err = screenshotStanding(context.Background(), spdb, shotSess, req, "user:")
	assert.Error(t, err, "an empty subject is never checked")

	d := &artifactViewDeps{}
	_, err = d.Standing(context.Background(), shotSess, req, "user:approver@example.com")
	assert.Error(t, err, "no SpiceDB client: refused, never a nil-pointer call")
}
