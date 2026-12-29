package browsertoolbox

import (
	"context"
	"encoding/json"
	"testing"

	jsonpatchv5 "github.com/evanphx/json-patch/v5"
	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	registrationv1 "k8s.io/api/admissionregistration/v1"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/manifests"
)

const (
	alice     = "alice@example.com"
	bob       = "bob@example.com"
	gitopsSA  = "system:serviceaccount:gitops:application-controller"
	recordKey = v1.AnnotationBrowserUnattendedMarkedBy
)

func toolbox(annotation string, sites ...v1.BrowserSite) *v1.BrowserToolbox {
	tb := &v1.BrowserToolbox{
		TypeMeta:   metav1.TypeMeta{APIVersion: "agentprimitives.authzed.com/v1alpha1", Kind: "BrowserToolbox"},
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: v1.BrowserToolboxSpec{Access: v1.BrowserAccess{
			Mode: "allowlist", Identity: "web-creds", Sites: sites,
		}},
	}
	if annotation != "" {
		tb.Annotations = map[string]string{recordKey: annotation}
	}
	return tb
}

func unattended(host string) v1.BrowserSite { return v1.BrowserSite{Host: host, Unattended: true} }
func attended(host string) v1.BrowserSite   { return v1.BrowserSite{Host: host} }

func record(t *testing.T, marks map[string]v1.BrowserUnattendedMark) string {
	t.Helper()
	value, err := v1.EncodeBrowserUnattendedMarks(marks)
	require.NoError(t, err)
	return value
}

// admit runs the handler on a request by requester and returns the record the
// admitted object carries ("" when it carries none) and the patch it applied.
func admit(t *testing.T, op admissionv1.Operation, old, obj *v1.BrowserToolbox, requester string) (string, []jsonpatch.JsonPatchOperation) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	h := New(admission.NewDecoder(scheme))

	raw, err := json.Marshal(obj)
	require.NoError(t, err)
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op,
		Namespace: "default",
		Name:      obj.Name,
		Object:    runtime.RawExtension{Raw: raw},
		UserInfo:  authv1.UserInfo{Username: requester},
	}}
	if old != nil {
		oldRaw, err := json.Marshal(old)
		require.NoError(t, err)
		req.OldObject = runtime.RawExtension{Raw: oldRaw}
	}
	resp := h.Handle(context.Background(), req)
	require.True(t, resp.Allowed, "the handler never refuses: %v", resp.Result)

	// Apply the patch to see what the API server would store.
	patched := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &patched))
	if len(resp.Patches) > 0 {
		patchRaw, err := json.Marshal(resp.Patches)
		require.NoError(t, err)
		doc, err := jsonpatchApply(raw, patchRaw)
		require.NoError(t, err)
		patched = map[string]any{}
		require.NoError(t, json.Unmarshal(doc, &patched))
	}
	meta, _ := patched["metadata"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	value, _ := annotations[recordKey].(string)
	return value, resp.Patches
}

func TestHandle_RecordsWhoMarkedEachSiteUnattended(t *testing.T) {
	aliceMarked := map[string]v1.BrowserUnattendedMark{"app.example.com": {By: alice, Kind: v1.UnattendedMarkedByUser}}

	cases := []struct {
		name      string
		op        admissionv1.Operation
		old       *v1.BrowserToolbox
		obj       *v1.BrowserToolbox
		requester string
		want      map[string]v1.BrowserUnattendedMark
	}{
		{
			name:      "create with an unattended site: the requester is recorded",
			op:        admissionv1.Create,
			obj:       toolbox("", unattended("app.example.com"), attended("portal.example.com")),
			requester: alice,
			want:      aliceMarked,
		},
		{
			name:      "create by a GitOps controller: recorded as the service account it is",
			op:        admissionv1.Create,
			obj:       toolbox("", unattended("app.example.com")),
			requester: gitopsSA,
			want:      map[string]v1.BrowserUnattendedMark{"app.example.com": {By: gitopsSA, Kind: v1.UnattendedMarkedByServiceAccount}},
		},
		{
			name:      "create carrying a forged record: replaced by the real requester",
			op:        admissionv1.Create,
			obj:       toolbox(`{"app.example.com":{"by":"someone-else","kind":"user"}}`, unattended("app.example.com")),
			requester: alice,
			want:      aliceMarked,
		},
		{
			name:      "create with no unattended site but a forged record: the record is removed",
			op:        admissionv1.Create,
			obj:       toolbox(`{"app.example.com":{"by":"someone-else","kind":"user"}}`, attended("app.example.com")),
			requester: alice,
			want:      nil,
		},
		{
			name: "update by someone else that keeps the site unattended: the original marker is kept",
			op:   admissionv1.Update,
			old:  toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`, unattended("app.example.com")),
			obj: toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`,
				unattended("app.example.com"), attended("new.example.com")),
			requester: bob,
			want:      aliceMarked,
		},
		{
			name:      "update that edits the record to name someone else: restored from what was stored",
			op:        admissionv1.Update,
			old:       toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`, unattended("app.example.com")),
			obj:       toolbox(`{"app.example.com":{"by":"bob@example.com","kind":"user"}}`, unattended("app.example.com")),
			requester: bob,
			want:      aliceMarked,
		},
		{
			name:      "update that drops the record: restored from what was stored",
			op:        admissionv1.Update,
			old:       toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`, unattended("app.example.com")),
			obj:       toolbox("", unattended("app.example.com")),
			requester: bob,
			want:      aliceMarked,
		},
		{
			name:      "update that un-marks the site: its record is dropped",
			op:        admissionv1.Update,
			old:       toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`, unattended("app.example.com")),
			obj:       toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`, attended("app.example.com")),
			requester: bob,
			want:      nil,
		},
		{
			name:      "update that marks the site again after it was un-marked: a new event, recorded as the new requester",
			op:        admissionv1.Update,
			old:       toolbox("", attended("app.example.com")),
			obj:       toolbox("", unattended("app.example.com")),
			requester: bob,
			want:      map[string]v1.BrowserUnattendedMark{"app.example.com": {By: bob, Kind: v1.UnattendedMarkedByUser}},
		},
		{
			name:      "a toolbox marked before the record existed: stays not recorded, never attributed to the updater",
			op:        admissionv1.Update,
			old:       toolbox("", unattended("app.example.com")),
			obj:       toolbox("", unattended("app.example.com")),
			requester: bob,
			want:      nil,
		},
		{
			name:      "a stored record that does not parse: carried sites stay unrecorded",
			op:        admissionv1.Update,
			old:       toolbox(`not json`, unattended("app.example.com")),
			obj:       toolbox(`not json`, unattended("app.example.com")),
			requester: bob,
			want:      nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := admit(t, tc.op, tc.old, tc.obj, tc.requester)
			if tc.want == nil {
				assert.Empty(t, got, "no record")
				return
			}
			assert.Equal(t, record(t, tc.want), got)
		})
	}
}

// A byte-identical re-apply must change nothing: the handler computes the value
// already stored, so it patches nothing and the API server has nothing to write.
func TestHandle_IdenticalReapplyPatchesNothing(t *testing.T) {
	stored := toolbox(`{"app.example.com":{"by":"alice@example.com","kind":"user"}}`, unattended("app.example.com"))
	got, patches := admit(t, admissionv1.Update, stored, stored.DeepCopy(), alice)
	assert.Equal(t, stored.Annotations[recordKey], got)
	assert.Empty(t, patches, "an unchanged object gets no patch")
}

// The shipped configuration: failurePolicy Fail and a matchCondition that sends
// every request that could set the record to the handler, and no other.
func TestShippedConfiguration(t *testing.T) {
	docs, err := manifests.Split(manifests.Install)
	require.NoError(t, err)
	var hook *registrationv1.MutatingWebhook
	for _, doc := range docs {
		if doc.GetKind() != "MutatingWebhookConfiguration" {
			continue
		}
		var config registrationv1.MutatingWebhookConfiguration
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(doc.Object, &config))
		for i := range config.Webhooks {
			if config.Webhooks[i].Name == "unattended.browsertoolbox.agentprimitives.authzed.com" {
				hook = &config.Webhooks[i]
			}
		}
	}
	require.NotNil(t, hook, "the webhook ships in the install bundle")
	require.NotNil(t, hook.FailurePolicy)
	assert.Equal(t, registrationv1.Fail, *hook.FailurePolicy, "the record must not be forgeable during an outage")
	require.NotNil(t, hook.ClientConfig.Service)
	assert.Equal(t, Path, *hook.ClientConfig.Service.Path)
	require.Len(t, hook.Rules, 1)
	assert.Equal(t, []string{"browsertoolboxes"}, hook.Rules[0].Resources)
	require.Len(t, hook.MatchConditions, 1)

	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("request", cel.DynType))
	require.NoError(t, err)
	ast, issues := env.Compile(hook.MatchConditions[0].Expression)
	require.NoError(t, issues.Err())
	program, err := env.Program(ast)
	require.NoError(t, err)

	object := func(annotated bool, sites ...map[string]any) map[string]any {
		access := map[string]any{"mode": "allowlist"}
		if sites != nil {
			list := make([]any, 0, len(sites))
			for _, s := range sites {
				list = append(list, s)
			}
			access["sites"] = list
		}
		meta := map[string]any{"name": "web"}
		if annotated {
			meta["annotations"] = map[string]any{recordKey: "{}"}
		}
		return map[string]any{"metadata": meta, "spec": map[string]any{"access": access}}
	}
	site := func(unattended bool) map[string]any {
		return map[string]any{"host": "app.example.com", "unattended": unattended}
	}
	for _, tc := range []struct {
		name   string
		object map[string]any
		routed bool
	}{
		{"an unattended site", object(false, site(true)), true},
		{"a forged record on a toolbox with no unattended site", object(true, site(false)), true},
		{"a forged record and no sites at all", object(true), true},
		{"only attended sites and no record", object(false, site(false)), false},
		{"no sites and no record", object(false), false},
	} {
		t.Run("routes "+tc.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]any{"object": tc.object, "oldObject": nil, "request": map[string]any{"operation": "UPDATE"}})
			require.NoError(t, err)
			assert.Equal(t, tc.routed, out.Value())
		})
	}
}

// jsonpatchApply applies an RFC 6902 patch, as the API server does with a
// mutating webhook's response.
func jsonpatchApply(doc, patch []byte) ([]byte, error) {
	p, err := jsonpatchv5.DecodePatch(patch)
	if err != nil {
		return nil, err
	}
	return p.Apply(doc)
}
