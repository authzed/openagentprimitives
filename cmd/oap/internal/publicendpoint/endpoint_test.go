package publicendpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/kube"
	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/adoptguard"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
)

// demoLocalURL is a stand-in for whatever address a caller says webd answers on
// from the host. The value is not special here — what each caller's real one
// has to agree with is pinned where that caller lives (installcmd's
// TestPublicEndpointLocalURLMatchesTheConfigMapSeedByteForByte).
const demoLocalURL = "http://localhost:8080"

// TestEnsureWebd_IsRefusedOnAKindWithRealIngress is the
// creation-side half of the policy. The reconciler refuses too, but by then the
// CR exists and someone has been told a tunnel is coming.
func TestEnsureWebd_IsRefusedOnAKindWithRealIngress(t *testing.T) {
	for _, key := range []string{cloud.KeyDefault, cloud.KeyGKE, cloud.KeyEKS, cloud.KeyAKS} {
		t.Run(key+": refused, and nothing is written", func(t *testing.T) {
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

			err := EnsureWebd(ctx, &bytes.Buffer{}, c, cloud.MustFor(key), demoLocalURL, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), key, "the refusal must name the kind that answered")
			assert.Contains(t, err.Error(), "ingress", "and say what to use instead")

			var got v1alpha1.PublicEndpointList
			require.NoError(t, c.List(ctx, &got))
			assert.Empty(t, got.Items, "a refused creation must write nothing at all")
		})
	}
}

// TestEnsureWebd_CreatesOneTargetingWebdOnATunnelKind pins the
// whole created spec, because every field of it is load-bearing: the target is
// what makes this endpoint the ConfigMap's owner, the provider is a registry
// key the operator resolves, and localURL is the value the controller
// publishes while no tunnel is up.
func TestEnsureWebd_CreatesOneTargetingWebdOnATunnelKind(t *testing.T) {
	for _, key := range []string{cloud.KeyLocal, cloud.KeyDesktop} {
		t.Run(key+": one endpoint, targeting webd", func(t *testing.T) {
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

			require.NoError(t, EnsureWebd(ctx, &bytes.Buffer{}, c, cloud.MustFor(key), demoLocalURL, nil))

			var pe v1alpha1.PublicEndpoint
			require.NoError(t, c.Get(ctx, types.NamespacedName{Name: WebdName}, &pe))
			assert.Equal(t, cloud.WebdServiceNamespace, pe.Spec.Target.Namespace)
			assert.Equal(t, cloud.WebdServiceName, pe.Spec.Target.Service)
			assert.Equal(t, cloud.WebdServicePort, pe.Spec.Target.Port)
			assert.True(t, cloud.IsWebdTarget(pe.Spec.Target.Namespace, pe.Spec.Target.Service),
				"only an endpoint the controller recognizes as webd's may publish webd's external URL")
			assert.Equal(t, tunnelProviderNgrok, pe.Spec.Provider)
			assert.Equal(t, cloud.WebdServiceNamespace, pe.Spec.AuthTokenRef.Namespace,
				"the ref must carry a namespace: this CRD is cluster-scoped")
			assert.Equal(t, NgrokAuthTokenSecret, pe.Spec.AuthTokenRef.Name)
			assert.Equal(t, NgrokAuthTokenKey, pe.Spec.AuthTokenRef.Key)
			assert.Equal(t, demoLocalURL, pe.Spec.LocalURL)
			assert.Empty(t, pe.Spec.ReservedDomain, "install pins no domain; the provider assigns one per session")
		})
	}
}

// TestEnsureWebd_LeavesAnExistingEndpointAlone: a re-install must
// not stomp a live tunnel's spec, which by then may carry a reservedDomain or a
// provider an operator chose.
func TestEnsureWebd_LeavesAnExistingEndpointAlone(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()
	strat := cloud.MustFor(cloud.KeyLocal)

	require.NoError(t, EnsureWebd(ctx, &bytes.Buffer{}, c, strat, demoLocalURL, nil))

	var pe v1alpha1.PublicEndpoint
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: WebdName}, &pe))
	pe.Spec.ReservedDomain = "demo-org.ngrok.app"
	require.NoError(t, c.Update(ctx, &pe))

	require.NoError(t, EnsureWebd(ctx, &bytes.Buffer{}, c, strat, "http://127.0.0.1:17080", nil),
		"a second install must succeed")

	var after v1alpha1.PublicEndpoint
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: WebdName}, &after))
	assert.Equal(t, "demo-org.ngrok.app", after.Spec.ReservedDomain,
		"re-install must not discard a reserved domain an operator set")
	assert.Equal(t, demoLocalURL, after.Spec.LocalURL,
		"nor rewrite the local URL from a different caller's idea of it")

	var all v1alpha1.PublicEndpointList
	require.NoError(t, c.List(ctx, &all))
	assert.Len(t, all.Items, 1, "the cluster has exactly one front door")
}

// TestEnsureWebd_RefusesAnEmptyLocalURL. The CRD marks the field
// required, so the apiserver would refuse too — but the fake client does not
// run CRD validation, and neither does a caller that forgot to pass one. A
// guessed or empty local address 404s webd for every route.
func TestEnsureWebd_RefusesAnEmptyLocalURL(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

	err := EnsureWebd(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyLocal), "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "localURL")

	var got v1alpha1.PublicEndpointList
	require.NoError(t, c.List(ctx, &got))
	assert.Empty(t, got.Items)
}

func TestEnsureNgrokAuthTokenSecret(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		preSeed func(*fake.ClientBuilder) *fake.ClientBuilder
		want    string // "" means "no Secret at all"
	}{
		{
			name: "no NGROK_AUTHTOKEN: no Secret, and no error — the endpoint stays Pending",
			env:  "",
			want: "",
		},
		{
			name: "NGROK_AUTHTOKEN set: forwarded into the Secret the endpoint references",
			env:  "demo-authtoken-value",
			want: "demo-authtoken-value",
		},
		{
			name: "an existing Secret is never overwritten from a stale shell",
			env:  "demo-authtoken-value",
			preSeed: func(b *fake.ClientBuilder) *fake.ClientBuilder {
				sec := &corev1.Secret{}
				sec.Namespace = cloud.WebdServiceNamespace
				sec.Name = NgrokAuthTokenSecret
				sec.Data = map[string][]byte{NgrokAuthTokenKey: []byte("rotated-by-the-operator")}
				return b.WithObjects(sec)
			},
			want: "rotated-by-the-operator",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ngrokAuthTokenEnv, tc.env)
			ctx := context.Background()
			b := fake.NewClientBuilder().WithScheme(kube.Scheme)
			if tc.preSeed != nil {
				b = tc.preSeed(b)
			}
			c := b.Build()

			var out bytes.Buffer
			require.NoError(t, ensureNgrokAuthTokenSecret(ctx, &out, c, nil))

			var sec corev1.Secret
			err := c.Get(ctx, types.NamespacedName{
				Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret,
			}, &sec)
			if tc.want == "" {
				assert.Error(t, err, "no token means no Secret to create")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(sec.Data[NgrokAuthTokenKey]))
			assert.NotContains(t, out.String(), tc.want, "a credential must never be narrated")
		})
	}
}

// TestEveryPublicEndpointCreationGoesThroughTheCheckedHelper is the structural
// guarantee that no creation path can skip cloud.CheckPublicEndpointAllowed.
//
// One caller being missed is exactly how this class of defect survives: the
// check is correct, one path calls it, and the second path added six weeks
// later does not. So rather than asserting that today's callers call it, this
// asserts there is only one place a PublicEndpoint can be NAMED at all —
// EnsureWebd's file, whose helper begins with the check.
//
// THE EXEMPTION IS ONE PATH, AND IT MOVES RATHER THAN MULTIPLYING. A second
// caller that needs to name the type routes through this package instead, and
// if the door itself ever moves again, this string moves with it. A second
// exempt file re-opens the hole the guard exists to close.
//
// Two things it is careful about, because a guard with a hole is worse than no
// guard — it reads as coverage:
//
//   - The exemption is the ONE repo-relative path, never a base name. A base
//     name would exempt any file called endpoint.go anywhere, which is a name
//     several packages under cmd/ could plausibly pick — and precisely the
//     file this must not wave through.
//   - It flags any REFERENCE to the type, not only composite literals.
//     `pe := new(v1alpha1.PublicEndpoint); pe.Spec.Provider = "ngrok";
//     c.Create(ctx, pe)` builds one without a literal anywhere, and new(expr)
//     is idiomatic in this repo. Naming the type is the thing to notice; a
//     read that genuinely needs to name it (a Get into a local) is rare enough
//     to be worth adding here on purpose.
//
// Scoped to cmd/ and internal/ (both roots — a scan rooted at cmd/ alone would
// keep passing while guarding nothing on the server side). pkg/ is excluded on
// purpose: the reconciler and the API types legitimately name the object, and
// the reconciler runs its own copy of the gate.
func TestEveryPublicEndpointCreationGoesThroughTheCheckedHelper(t *testing.T) {
	// The one exempt file, as a repo-relative path.
	theOneDoor := filepath.Join("cmd", "oap", "internal", "publicendpoint", "endpoint.go")

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	require.NoError(t, err)

	// Sanity: the exemption must name a file that exists. A typo'd path would
	// make this test pass by exempting nothing and finding nothing, which is
	// the same green as real coverage.
	_, statErr := os.Stat(filepath.Join(repoRoot, theOneDoor))
	require.NoError(t, statErr, "the exempt path must name a real file")

	var offenders []string
	for _, root := range []string{"cmd", "internal"} {
		dir := filepath.Join(repoRoot, root)
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(repoRoot, path)
			if rerr != nil {
				rel = path
			}
			if rel == theOneDoor {
				return nil
			}
			f, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if perr != nil {
				// A file this test cannot parse is a file it cannot clear.
				offenders = append(offenders, rel+": "+perr.Error())
				return nil
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if typeNameOf(n) == "PublicEndpoint" {
					offenders = append(offenders, rel)
					return false
				}
				return true
			})
			return nil
		}))
	}

	assert.Empty(t, offenders,
		"a PublicEndpoint is named outside %s, so it can be built and created without "+
			"cloud.CheckPublicEndpointAllowed; route the creation through EnsureWebdPublicEndpoint instead",
		theOneDoor)
}

// typeNameOf renders the bare type name an expression names —
// "PublicEndpoint" for `v1alpha1.PublicEndpoint`, `PublicEndpoint{}`,
// `&v1alpha1.PublicEndpoint{}` and `new(v1alpha1.PublicEndpoint)` alike, and
// "PublicEndpointList" (a different name, deliberately not matched) for a list
// read. Anything else yields "".
func typeNameOf(n ast.Node) string {
	switch t := n.(type) {
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.CompositeLit:
		return typeNameOf(t.Type)
	case *ast.Ident:
		return t.Name
	default:
		return ""
	}
}

// TestEnsureWebd_WritesNoCredentialOnARefusedKind. The Secret
// used to be materialized beside the call site, before the refusal ran — safe
// only because a second gate happened to exclude the refusing kinds, and
// invisible to the AST guard, which watches for PublicEndpoint construction
// and not for Secrets. Behind the check, an ngrok token cannot land on a
// cluster that then refuses every tunnel it could open.
func TestEnsureWebd_WritesNoCredentialOnARefusedKind(t *testing.T) {
	t.Setenv(ngrokAuthTokenEnv, "demo-authtoken-value")
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

	require.Error(t, EnsureWebd(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyGKE), demoLocalURL, nil))

	var sec corev1.Secret
	err := c.Get(ctx, types.NamespacedName{
		Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret,
	}, &sec)
	assert.Error(t, err, "a refused kind must not be left holding a tunnel credential")

	// And the allowed kind still gets one, so the assertion above is about the
	// refusal and not about the Secret never being written at all.
	allowed := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()
	require.NoError(t, EnsureWebd(ctx, &bytes.Buffer{}, allowed, cloud.MustFor(cloud.KeyLocal), demoLocalURL, nil))
	require.NoError(t, allowed.Get(ctx, types.NamespacedName{
		Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret,
	}, &sec))
	assert.Equal(t, "demo-authtoken-value", string(sec.Data[NgrokAuthTokenKey]))
}

// TestPublicEndpointGuardExemptsOnlyTheOneRepoPath drives the guard's own
// walker over a fixture tree, because both of its escape hatches were closed
// on the strength of an argument and an argument is not evidence. A guard with
// a hole is worse than no guard: it reads as coverage.
func TestPublicEndpointGuardExemptsOnlyTheOneRepoPath(t *testing.T) {
	cases := []struct {
		name string
		file string
		src  string
		want bool // true = must be flagged
	}{
		{
			name: "a composite literal is flagged",
			file: "creator.go",
			src:  "package p\nimport v1 \"x\"\nfunc f() any { return &v1.PublicEndpoint{} }\n",
			want: true,
		},
		{
			name: "new(T) with no literal anywhere is flagged too",
			file: "creator.go",
			src:  "package p\nimport v1 \"x\"\nfunc f() any { pe := new(v1.PublicEndpoint); return pe }\n",
			want: true,
		},
		{
			name: "a file merely named endpoint.go in another package is NOT exempt",
			file: "endpoint.go",
			src:  "package p\nimport v1 \"x\"\nfunc f() any { return &v1.PublicEndpoint{} }\n",
			want: true,
		},
		{
			name: "reading a PublicEndpointList is not naming a PublicEndpoint",
			file: "reader.go",
			src:  "package p\nimport v1 \"x\"\nfunc f() any { var l v1.PublicEndpointList; return &l }\n",
			want: false,
		},
		{
			name: "an unrelated type is not flagged",
			file: "other.go",
			src:  "package p\nimport v1 \"x\"\nfunc f() any { return &v1.Channel{} }\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), tc.file, tc.src, 0)
			require.NoError(t, err)
			var flagged bool
			ast.Inspect(f, func(n ast.Node) bool {
				if typeNameOf(n) == "PublicEndpoint" {
					flagged = true
					return false
				}
				return true
			})
			assert.Equal(t, tc.want, flagged)
		})
	}
}

// ————————————————————————————————————————————————————————————————————————
// The on-demand path: everything install answers from its flags, answered
// from the cluster instead.
// ————————————————————————————————————————————————————————————————————————

const demoDesktopURL = "http://127.0.0.1:17080"

func TestPrepareWebdOnDemandIsReadOnlyAndKeepsTheTokenPrivate(t *testing.T) {
	t.Setenv(ngrokAuthTokenEnv, "")
	mutations := 0
	record := func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		mutations++
		return cli.Create(ctx, obj, opts...)
	}
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).
		WithObjects(externalURLConfigMap(demoDesktopURL)).
		WithInterceptorFuncs(interceptor.Funcs{Create: record}).Build()
	const token = "private-planned-ngrok-token"
	asked := 0

	planned, err := PrepareWebdOnDemand(context.Background(), c, cloud.MustFor(cloud.KeyDesktop), func(context.Context) (string, error) {
		asked++
		return token, nil
	})
	require.NoError(t, err)
	assert.True(t, planned.NeedsReadyURL())
	assert.Equal(t, 1, asked)
	assert.Zero(t, mutations, "planning may Get/List, but must never Create/Patch/Update/Delete")
	assert.NotContains(t, fmt.Sprintf("%#v", planned), token)
	assert.Contains(t, planned.SensitiveValues(), token)
}

func TestPrepareWebdOnDemandRecordsDeclineWithoutKeepingTheLoopbackAnswer(t *testing.T) {
	t.Setenv(ngrokAuthTokenEnv, "")
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).
		WithObjects(externalURLConfigMap(demoDesktopURL)).Build()

	planned, err := PrepareWebdOnDemand(context.Background(), c, cloud.MustFor(cloud.KeyDesktop), func(context.Context) (string, error) {
		return "", nil
	})

	require.NoError(t, err)
	assert.False(t, planned.NeedsReadyURL())
	assert.True(t, planned.ReplacesLocalURL(), "the channel wizard must ask for a reachable URL during planning")
	assert.Empty(t, planned.SensitiveValues())
	assert.Empty(t, planned.MissingCredential(), "an operator who was asked and declined is not missing anything")
}

// TestPrepareWebdOnDemandWithNobodyToAsk is the unattended half of the plan. A
// credential the run can reach still opens the tunnel, exactly as it does for
// an operator who typed one. With none, no endpoint is planned — it would sit
// at Pending for as long as it existed, and the bounded wait behind it could
// only run out — but that is not recorded as a decline: nobody chose to stay
// private, so the plan says what is missing for the caller to report.
func TestPrepareWebdOnDemandWithNobodyToAsk(t *testing.T) {
	tokenSecret := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: NgrokAuthTokenSecret, Namespace: cloud.WebdServiceNamespace},
			Data:       data,
		}
	}
	// An endpoint with no status is one that has not reached Ready: the shape
	// a previous run leaves behind when it created one with no credential.
	pendingEndpoint := &v1alpha1.PublicEndpoint{ObjectMeta: metav1.ObjectMeta{Name: WebdName}}
	cases := []struct {
		name        string
		env         string
		objs        []client.Object
		wantEnsure  bool
		wantMissing bool
	}{
		{
			name:        "no credential anywhere: no endpoint is planned, and the plan says what is missing",
			wantMissing: true,
		},
		{
			name:        "a Secret with no token key answers nothing: still missing",
			objs:        []client.Object{tokenSecret(nil)},
			wantMissing: true,
		},
		{
			name:        "a Pending endpoint and no credential: nothing to wait for either",
			objs:        []client.Object{pendingEndpoint},
			wantMissing: true,
		},
		{
			name:        "a whitespace-only token in the environment is no token: still missing",
			env:         " \t ",
			wantMissing: true,
		},
		{
			name:        "a Pending endpoint and a whitespace-only token: still missing",
			env:         "  ",
			objs:        []client.Object{pendingEndpoint},
			wantMissing: true,
		},
		{
			name:       "the environment holds a token: the tunnel is opened and waited for",
			env:        "private-unattended-token",
			wantEnsure: true,
		},
		{
			name:       "the cluster holds a token: the tunnel is opened and waited for",
			objs:       []client.Object{tokenSecret(map[string][]byte{NgrokAuthTokenKey: []byte("stored-token")})},
			wantEnsure: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ngrokAuthTokenEnv, tc.env)
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).
				WithObjects(append([]client.Object{externalURLConfigMap(demoDesktopURL)}, tc.objs...)...).Build()

			planned, err := PrepareWebdOnDemand(context.Background(), c, cloud.MustFor(cloud.KeyDesktop), nil)

			require.NoError(t, err)
			assert.Equal(t, tc.wantEnsure, planned.NeedsReadyURL())
			assert.True(t, planned.ReplacesLocalURL(), "the loopback address is never a webhook address")
			if !tc.wantMissing {
				assert.Empty(t, planned.MissingCredential())
				return
			}
			missing := planned.MissingCredential()
			assert.Contains(t, missing, cloud.WebdServiceNamespace+"/"+NgrokAuthTokenSecret)
			assert.Contains(t, missing, ngrokAuthTokenEnv, "it must name what supplies the credential")
			assert.Contains(t, missing, "no usable tunnel credential")
			assert.Contains(t, missing, ngrokAuthTokenEnv+" is empty or unset",
				"a whitespace-only value is set, and is still no credential")
			// The same plan is returned whether or not an endpoint already
			// exists, so the message may not say that none does.
			for _, claim := range []string{"no tunnel was opened", "was opened", "is not set"} {
				assert.NotContains(t, missing, claim)
			}
		})
	}
}

// TestWebdOnDemandPlanWithNoCredentialAppliesNothing: the plan an unattended
// run with no credential is handed executes to no write and no wait.
func TestWebdOnDemandPlanWithNoCredentialAppliesNothing(t *testing.T) {
	t.Setenv(ngrokAuthTokenEnv, "")
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).
		WithObjects(externalURLConfigMap(demoDesktopURL)).Build()
	planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.NoError(t, err)

	var out bytes.Buffer
	_, err = planned.Apply(ctx, &out, c, cloud.MustFor(cloud.KeyDesktop), time.Millisecond)

	require.NoError(t, err, "there is no endpoint to time out on")
	assert.Empty(t, out.String())
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: WebdName}, &v1alpha1.PublicEndpoint{})))
}

func TestWebdOnDemandPlanRollbackDeletesOnlyPrerequisitesCreatedByThisApply(t *testing.T) {
	t.Setenv(ngrokAuthTokenEnv, "private-rollback-token")
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).
		WithObjects(externalURLConfigMap(demoDesktopURL)).Build()
	planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.NoError(t, err)

	receipt, err := planned.Apply(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), time.Millisecond)
	require.Error(t, err, "the fake controller never publishes a URL")
	require.NotNil(t, receipt, "a partial resolution still needs a cleanup receipt")
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: WebdName}, &v1alpha1.PublicEndpoint{}))
	require.NoError(t, c.Get(ctx, types.NamespacedName{
		Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret,
	}, &corev1.Secret{}))

	require.NoError(t, receipt.Rollback(ctx, c))
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: WebdName}, &v1alpha1.PublicEndpoint{})))
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{
		Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret,
	}, &corev1.Secret{})))
}

// apiserverIdentity gives the fake client the two halves of object identity an
// apiserver has and it lacks: every created object gets a distinct UID, and a
// delete carrying a UID precondition is refused when the object under that name
// is a different one. Rollback's whole safety argument is about identity, so a
// fixture in which every UID is empty and every UID precondition passes cannot
// tell "the object this run created" from "an object of the same name".
//
// beforeSecretWrite, when set, runs once, immediately before the first delete
// or update of a Secret reaches the cluster: it is a write by someone else that
// lands in the gap between rollback's read and rollback's own write.
func apiserverIdentity(beforeSecretWrite func(ctx context.Context, c client.Client)) interceptor.Funcs {
	var n int
	race := func(ctx context.Context, c client.Client, obj client.Object) {
		if _, isSecret := obj.(*corev1.Secret); isSecret && beforeSecretWrite != nil {
			interleaved := beforeSecretWrite
			beforeSecretWrite = nil
			interleaved(ctx, c)
		}
	}
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			n++
			obj.SetUID(types.UID(fmt.Sprintf("fixture-uid-%d", n)))
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			race(ctx, c, obj)
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			race(ctx, c, obj)
			var applied client.DeleteOptions
			applied.ApplyOptions(opts)
			if applied.Preconditions != nil && applied.Preconditions.UID != nil {
				current, ok := obj.DeepCopyObject().(client.Object)
				if !ok {
					return fmt.Errorf("fixture: %T is not a client.Object", obj)
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}
				if current.GetUID() != *applied.Preconditions.UID {
					return apierrors.NewConflict(schema.GroupResource{Resource: "fixture"}, obj.GetName(),
						fmt.Errorf("Precondition failed: UID in precondition: %s, UID in object meta: %s",
							*applied.Preconditions.UID, current.GetUID()))
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
}

var (
	rollbackEndpointKey = types.NamespacedName{Name: WebdName}
	rollbackSecretKey   = types.NamespacedName{Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret}
)

const (
	// rollbackRunToken is the credential the run under test finds in its
	// environment and writes; rollbackRotatedToken is one a person put there
	// afterwards. Neither may ever appear in what rollback reports.
	rollbackRunToken     = "fixture-run-token"
	rollbackRotatedToken = "fixture-rotated-by-hand"
)

// adoptCredential is the endpoint controller's first reconcile as the
// credential Secret sees it: the adoption label and an owner annotation, and
// nothing about the token.
func adoptCredential(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, rollbackSecretKey, &sec))
	sec.Labels = map[string]string{adoptguard.AdoptedLabel: "true"}
	sec.Annotations = map[string]string{"fixture.demo.test/owner": "/" + WebdName}
	require.NoError(t, c.Update(ctx, &sec))
}

// rotateCredential is a person replacing the token in the Secret by hand.
func rotateCredential(ctx context.Context, c client.Client) error {
	var sec corev1.Secret
	if err := c.Get(ctx, rollbackSecretKey, &sec); err != nil {
		return err
	}
	sec.Data[NgrokAuthTokenKey] = []byte(rollbackRotatedToken)
	return c.Update(ctx, &sec)
}

// TestWebdOnDemandPlanRollbackAfterTheClusterMovedOn is what a failed install
// leaves behind. The receipt is taken during Apply; the rollback runs later,
// and in between the cluster does not hold still.
//
// The endpoint's controller writes to BOTH objects as a matter of course. It
// adds a finalizer to the endpoint and rewrites its status on every transition,
// and it adopts the credential Secret on its first reconcile. So neither object
// can be required to be unchanged: on a real cluster neither ever is. The
// endpoint is identified by UID; the Secret by UID and by its token still being
// the value this run wrote, which is the one thing a controller never touches
// and a person rotating the credential always does.
func TestWebdOnDemandPlanRollbackAfterTheClusterMovedOn(t *testing.T) {
	cases := []struct {
		name string
		// between is what happens on the cluster after Apply returned its
		// receipt and before Rollback runs.
		between func(t *testing.T, ctx context.Context, c client.Client)
		// duringRollback is a write that lands after rollback has read the
		// Secret and before its delete reaches the cluster.
		duringRollback func(ctx context.Context, c client.Client) error
		wantErr        string
		endpointRemain bool
		secretRemain   bool
		// keptToken is what the credential key holds after rollback, for a
		// row whose Secret is kept; a nil value is a key that is gone.
		keptToken []byte
		// warnsOfPreference is whether the report says the kept Secret's token
		// will win over the environment next run. Only true of a Secret that
		// still holds one.
		warnsOfPreference bool
	}{
		{
			name: "the controller wrote status to the endpoint: the endpoint and the Secret are both removed",
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				var pe v1alpha1.PublicEndpoint
				require.NoError(t, c.Get(ctx, rollbackEndpointKey, &pe))
				pe.Status.Phase = v1alpha1.PublicEndpointPhaseFailed
				pe.Status.Conditions = []metav1.Condition{{
					Type:    v1alpha1.PublicEndpointConditionReady,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha1.ReasonPublicEndpointTunnelFailed,
					Message: "open ngrok tunnel: the provider refused the session",
				}}
				require.NoError(t, c.Update(ctx, &pe))
			},
		},
		{
			name:    "the controller adopted the Secret, changing only its metadata: the endpoint and the Secret are both removed",
			between: adoptCredential,
		},
		{
			name: "the endpoint was deleted and recreated by someone else: the replacement is refused and left alone",
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				var pe v1alpha1.PublicEndpoint
				require.NoError(t, c.Get(ctx, rollbackEndpointKey, &pe))
				require.NoError(t, c.Delete(ctx, &pe))
				require.NoError(t, c.Create(ctx, &v1alpha1.PublicEndpoint{
					ObjectMeta: metav1.ObjectMeta{Name: WebdName},
					Spec:       pe.Spec,
				}))
			},
			wantErr:        "UID",
			endpointRemain: true,
		},
		{
			name: "the token was rotated by hand after the controller adopted the Secret: the Secret is kept and reported",
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				adoptCredential(t, ctx, c)
				require.NoError(t, rotateCredential(ctx, c))
			},
			wantErr:           "no longer the value this install wrote",
			secretRemain:      true,
			keptToken:         []byte(rollbackRotatedToken),
			warnsOfPreference: true,
		},
		{
			name: "the token was emptied by hand: the Secret is kept, reported, and no stored token is claimed",
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				var sec corev1.Secret
				require.NoError(t, c.Get(ctx, rollbackSecretKey, &sec))
				sec.Data[NgrokAuthTokenKey] = []byte{}
				require.NoError(t, c.Update(ctx, &sec))
			},
			wantErr:      "no longer the value this install wrote",
			secretRemain: true,
			keptToken:    []byte{},
		},
		{
			name: "the Secret was replaced by another object holding no token: the replacement is kept, reported, and no stored token is claimed",
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				var sec corev1.Secret
				require.NoError(t, c.Get(ctx, rollbackSecretKey, &sec))
				require.NoError(t, c.Delete(ctx, &sec))
				require.NoError(t, c.Create(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: NgrokAuthTokenSecret, Namespace: cloud.WebdServiceNamespace},
				}))
			},
			wantErr:      "another actor replaced it",
			secretRemain: true,
		},
		{
			name: "the Secret was replaced by another object holding the same token: the replacement is kept and reported",
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				var sec corev1.Secret
				require.NoError(t, c.Get(ctx, rollbackSecretKey, &sec))
				require.NoError(t, c.Delete(ctx, &sec))
				require.NoError(t, c.Create(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: NgrokAuthTokenSecret, Namespace: cloud.WebdServiceNamespace},
					Data:       map[string][]byte{NgrokAuthTokenKey: []byte(rollbackRunToken)},
				}))
			},
			wantErr:           "another actor replaced it",
			secretRemain:      true,
			keptToken:         []byte(rollbackRunToken),
			warnsOfPreference: true,
		},
		{
			name:              "the token is rotated between rollback's read and its delete: the delete is refused and the rotation kept",
			duringRollback:    rotateCredential,
			wantErr:           "no longer the value this install wrote",
			secretRemain:      true,
			keptToken:         []byte(rollbackRotatedToken),
			warnsOfPreference: true,
		},
		{
			name: "the controller adopts the Secret between rollback's read and its delete: rollback re-reads and removes it",
			duringRollback: func(ctx context.Context, c client.Client) error {
				var sec corev1.Secret
				if err := c.Get(ctx, rollbackSecretKey, &sec); err != nil {
					return err
				}
				sec.Labels = map[string]string{adoptguard.AdoptedLabel: "true"}
				return c.Update(ctx, &sec)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ngrokAuthTokenEnv, rollbackRunToken)
			ctx := context.Background()
			var race func(context.Context, client.Client) error
			raced, raceErr := false, error(nil)
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).
				WithObjects(externalURLConfigMap(demoDesktopURL)).
				WithInterceptorFuncs(apiserverIdentity(func(ctx context.Context, c client.Client) {
					if race != nil {
						raced, raceErr = true, race(ctx, c)
					}
				})).Build()
			planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
			require.NoError(t, err)
			receipt, err := planned.Apply(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), time.Millisecond)
			require.Error(t, err, "nothing in this fixture publishes a URL")

			if tc.between != nil {
				tc.between(t, ctx, c)
			}
			race = tc.duringRollback
			err = receipt.Rollback(ctx, c)

			require.NoError(t, raceErr, "the interleaved write itself must land")
			require.Equal(t, tc.duringRollback != nil, raced, "whether a write was interleaved with rollback's own")
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr, "a refused cleanup is reported, never dropped")
				assert.NotContains(t, err.Error(), rollbackRunToken, "the report never carries a credential")
				assert.NotContains(t, err.Error(), rollbackRotatedToken, "the report never carries a credential")
				if tc.secretRemain {
					assert.Contains(t, err.Error(), NgrokAuthTokenSecret, "the report names the Secret it left")
					assert.Equal(t, tc.warnsOfPreference, strings.Contains(err.Error(), "in preference to"),
						"the report claims a stored token wins next run exactly when the Secret it left holds one")
				}
			}
			assert.Equal(t, tc.endpointRemain, c.Get(ctx, rollbackEndpointKey, &v1alpha1.PublicEndpoint{}) == nil,
				"whether webd's PublicEndpoint is still on the cluster")
			var sec corev1.Secret
			secretErr := c.Get(ctx, rollbackSecretKey, &sec)
			require.Equal(t, tc.secretRemain, secretErr == nil,
				"whether the tunnel credential Secret is still on the cluster")
			if tc.secretRemain {
				assert.Equal(t, tc.keptToken, sec.Data[NgrokAuthTokenKey],
					"the Secret rollback left is exactly as the other writer left it")
			}
		})
	}
}

// TestWebdOnDemandPlanRollbackOfASecretThisRunOnlyFilledIn. A Secret that was
// already on the cluster holding no token is not this run's to delete, but the
// token this run wrote into it is this run's to take back. Left there, a token
// the provider has just turned down is what the next run uses, in preference to
// a corrected one in the environment.
func TestWebdOnDemandPlanRollbackOfASecretThisRunOnlyFilledIn(t *testing.T) {
	const otherKey = "fixture-other-key"
	preexisting := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: NgrokAuthTokenSecret, Namespace: cloud.WebdServiceNamespace, UID: "fixture-preexisting-uid",
			},
			Data: data,
		}
	}
	cases := []struct {
		name    string
		secret  *corev1.Secret
		between func(t *testing.T, ctx context.Context, c client.Client)
		wantErr string
		// wantData is the whole of the Secret's data after rollback.
		wantData map[string][]byte
	}{
		{
			name:     "the Secret had no token key: the key is removed again and the rest is untouched",
			secret:   preexisting(map[string][]byte{otherKey: []byte("kept")}),
			wantData: map[string][]byte{otherKey: []byte("kept")},
		},
		{
			name:     "the Secret had an empty token key: the key is emptied again",
			secret:   preexisting(map[string][]byte{NgrokAuthTokenKey: {}, otherKey: []byte("kept")}),
			wantData: map[string][]byte{NgrokAuthTokenKey: {}, otherKey: []byte("kept")},
		},
		{
			name:     "the controller adopted the filled Secret: the key is still removed",
			secret:   preexisting(map[string][]byte{otherKey: []byte("kept")}),
			between:  adoptCredential,
			wantData: map[string][]byte{otherKey: []byte("kept")},
		},
		{
			name:   "the token was rotated by hand after this run filled it: the rotation is kept and reported",
			secret: preexisting(map[string][]byte{otherKey: []byte("kept")}),
			between: func(t *testing.T, ctx context.Context, c client.Client) {
				require.NoError(t, rotateCredential(ctx, c))
			},
			wantErr:  "no longer the value this install wrote",
			wantData: map[string][]byte{NgrokAuthTokenKey: []byte(rollbackRotatedToken), otherKey: []byte("kept")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ngrokAuthTokenEnv, rollbackRunToken)
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).
				WithObjects(externalURLConfigMap(demoDesktopURL), tc.secret).
				WithInterceptorFuncs(apiserverIdentity(nil)).Build()
			planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
			require.NoError(t, err)
			receipt, err := planned.Apply(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), time.Millisecond)
			require.Error(t, err, "nothing in this fixture publishes a URL")
			var filled corev1.Secret
			require.NoError(t, c.Get(ctx, rollbackSecretKey, &filled))
			require.Equal(t, rollbackRunToken, string(filled.Data[NgrokAuthTokenKey]), "the run filled the token in")

			if tc.between != nil {
				tc.between(t, ctx, c)
			}
			err = receipt.Rollback(ctx, c)

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr, "a refused cleanup is reported, never dropped")
				assert.NotContains(t, err.Error(), rollbackRunToken, "the report never carries a credential")
				assert.NotContains(t, err.Error(), rollbackRotatedToken, "the report never carries a credential")
			}
			var after corev1.Secret
			require.NoError(t, c.Get(ctx, rollbackSecretKey, &after),
				"a Secret this run did not create is never deleted by its rollback")
			assert.Equal(t, len(tc.wantData), len(after.Data), "no key is added or lost beyond the token")
			for k, want := range tc.wantData {
				got, present := after.Data[k]
				assert.True(t, present, "key %q is still present", k)
				assert.Equal(t, string(want), string(got), "key %q", k)
			}
			assert.True(t, apierrors.IsNotFound(c.Get(ctx, rollbackEndpointKey, &v1alpha1.PublicEndpoint{})),
				"the endpoint this run created is removed either way")
		})
	}
}

// TestWebdOnDemandPlanRollbackOfAFilledSecretThatKeepsConflicting. When every
// attempt to take back a token this run filled in is refused as a conflict, the
// Secret still holds that token, so the report must still say it is used in
// preference to the environment next run. Each attempt edits the Secret before
// its Update; the report has to describe the Secret as read, not that edit.
func TestWebdOnDemandPlanRollbackOfAFilledSecretThatKeepsConflicting(t *testing.T) {
	const otherKey = "fixture-other-key"
	cases := []struct {
		name string
		data map[string][]byte
	}{
		{
			name: "the Secret had no token key: the report still warns that the stored token wins next run",
			data: map[string][]byte{otherKey: []byte("kept")},
		},
		{
			name: "the Secret had an empty token key: the report still warns that the stored token wins next run",
			data: map[string][]byte{NgrokAuthTokenKey: {}, otherKey: []byte("kept")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ngrokAuthTokenEnv, rollbackRunToken)
			ctx := context.Background()
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: NgrokAuthTokenSecret, Namespace: cloud.WebdServiceNamespace, UID: "fixture-preexisting-uid",
				},
				Data: tc.data,
			}
			funcs := apiserverIdentity(nil)
			update := funcs.Update
			conflictSecretUpdates, conflicts := false, 0
			funcs.Update = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret && conflictSecretUpdates {
					conflicts++
					return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(),
						errors.New("fixture: the object has been modified"))
				}
				return update(ctx, c, obj, opts...)
			}
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).
				WithObjects(externalURLConfigMap(demoDesktopURL), secret).
				WithInterceptorFuncs(funcs).Build()
			planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
			require.NoError(t, err)
			receipt, err := planned.Apply(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), time.Millisecond)
			require.Error(t, err, "nothing in this fixture publishes a URL")

			conflictSecretUpdates = true
			err = receipt.Rollback(ctx, c)

			require.ErrorContains(t, err, "each of", "exhausted retries are reported, never dropped")
			assert.Equal(t, credentialRollbackAttempts, conflicts, "every attempt reached the cluster")
			assert.Contains(t, err.Error(), "in preference to",
				"the Secret still holds this run's token, so the report says it wins next run")
			assert.NotContains(t, err.Error(), rollbackRunToken, "the report never carries a credential")
			var after corev1.Secret
			require.NoError(t, c.Get(ctx, rollbackSecretKey, &after))
			assert.Equal(t, rollbackRunToken, string(after.Data[NgrokAuthTokenKey]),
				"the token this run filled in is still on the cluster")
		})
	}
}

func TestWebdOnDemandPlanRollbackNeverTargetsPreexistingObjects(t *testing.T) {
	ctx := context.Background()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: NgrokAuthTokenSecret, Namespace: cloud.WebdServiceNamespace},
		Data:       map[string][]byte{NgrokAuthTokenKey: []byte("preexisting-token")},
	}
	endpoint := &v1alpha1.PublicEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: WebdName},
		Status: v1alpha1.PublicEndpointStatus{
			Phase: v1alpha1.PublicEndpointPhaseReady, URL: "https://preexisting.example.test",
		},
	}
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(secret, endpoint).Build()
	planned, err := PrepareWebdOnDemand(ctx, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.NoError(t, err)
	receipt, err := planned.Apply(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), time.Second)
	require.NoError(t, err)

	require.NoError(t, receipt.Rollback(ctx, c))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: WebdName}, &v1alpha1.PublicEndpoint{}))
	require.NoError(t, c.Get(ctx, types.NamespacedName{
		Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret,
	}, &corev1.Secret{}))
}

// externalURLConfigMap is webd's external-URL ConfigMap holding trustedURL —
// the value that says both where webd is reachable locally and whether
// anything else already owns the answer.
func externalURLConfigMap(trustedURL string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      v1alpha1.WebdExternalURLConfigMap,
			Namespace: cloud.WebdServiceNamespace,
		},
		Data: map[string]string{
			v1alpha1.WebdTrustedURLKey: trustedURL,
			v1alpha1.WebdSandboxURLKey: trustedURL,
		},
	}
}

// TestEnsureWebdOnDemand_TakesTheLocalURLFromTheConfigMap. spec.localURL is
// required and deliberately not defaulted, and the on-demand callers cannot
// know it: the desktop binds 127.0.0.1 on a port it picks at runtime. The
// cluster already records it, and a guessed address 404s webd for every route.
func TestEnsureWebdOnDemand_TakesTheLocalURLFromTheConfigMap(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).
		WithObjects(externalURLConfigMap(demoDesktopURL)).Build()

	ensured, err := EnsureWebdOnDemand(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.NoError(t, err)
	assert.True(t, ensured)

	var pe v1alpha1.PublicEndpoint
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: WebdName}, &pe))
	assert.Equal(t, demoDesktopURL, pe.Spec.LocalURL,
		"the endpoint publishes this while no tunnel is up; it must be the address webd actually answers on")
}

// TestEnsureWebdOnDemand_StandsDownWhenWebdsExternalURLHasAnOwner is
// webdExternalURLHasAnotherOwner's question asked of the cluster. An endpoint
// created against either of these would hand the two ConfigMap keys to a
// controller that re-applies them under ForceOwnership every reconcile,
// rewriting a working public hostname to a loopback address.
func TestEnsureWebdOnDemand_StandsDownWhenWebdsExternalURLHasAnOwner(t *testing.T) {
	cases := []struct {
		name       string
		trustedURL string
		wantSaid   string
	}{
		{
			name:       "a real https host: the Gateway owns it, and it already works",
			trustedURL: "https://webd.demo.test",
			wantSaid:   "already reachable",
		},
		{
			name:       "empty: the --trusted-hostname seed, still waiting for its Gateway",
			trustedURL: "",
			wantSaid:   "spoken for",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).
				WithObjects(externalURLConfigMap(tc.trustedURL)).Build()

			var out bytes.Buffer
			ensured, err := EnsureWebdOnDemand(ctx, &out, c, cloud.MustFor(cloud.KeyDesktop), nil)
			require.NoError(t, err, "somebody else owning the URL is an answer, not a failure")
			assert.False(t, ensured)
			assert.Contains(t, out.String(), tc.wantSaid, "standing down silently is the same as forgetting to")

			var got v1alpha1.PublicEndpointList
			require.NoError(t, c.List(ctx, &got))
			assert.Empty(t, got.Items)
		})
	}
}

// TestEnsureWebdOnDemand_AnExistingEndpointShortCircuitsTheOwnershipQuestion.
// Once an endpoint is up, the ConfigMap carries the TUNNEL's own public URL —
// which reads as "somebody else owns this" to the check above, and would stand
// this path down against its own endpoint.
func TestEnsureWebdOnDemand_AnExistingEndpointShortCircuitsTheOwnershipQuestion(t *testing.T) {
	ctx := context.Background()
	live := &v1alpha1.PublicEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: WebdName},
		Spec:       v1alpha1.PublicEndpointSpec{LocalURL: demoDesktopURL},
		Status: v1alpha1.PublicEndpointStatus{
			Phase: v1alpha1.PublicEndpointPhaseReady,
			URL:   "https://demo-tunnel.demo.test",
		},
	}
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).
		WithObjects(externalURLConfigMap("https://demo-tunnel.demo.test"), live).Build()

	ensured, err := EnsureWebdOnDemand(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.NoError(t, err)
	assert.True(t, ensured, "an endpoint that already exists is an endpoint to wait on, not a URL somebody else owns")
}

// TestEnsureWebdOnDemand_RefusesOnAKindWithRealIngress: the refusal is asked
// FIRST so the operator is told the actionable thing. Without it a durable
// cluster hears that its external-URL ConfigMap is missing — a true sentence
// about the wrong question.
func TestEnsureWebdOnDemand_RefusesOnAKindWithRealIngress(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

	ensured, err := EnsureWebdOnDemand(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyGKE), nil)
	require.Error(t, err)
	assert.False(t, ensured)
	assert.Contains(t, err.Error(), cloud.KeyGKE, "the refusal must name the kind that answered")
	assert.Contains(t, err.Error(), "ingress")
}

// TestEnsureWebdOnDemand_RefusesWhenTheConfigMapIsMissing. There is no
// defaulting the local address, so "I do not know where webd answers" has to be
// said rather than guessed at.
func TestEnsureWebdOnDemand_RefusesWhenTheConfigMapIsMissing(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

	ensured, err := EnsureWebdOnDemand(ctx, &bytes.Buffer{}, c, cloud.MustFor(cloud.KeyDesktop), nil)
	require.Error(t, err)
	assert.False(t, ensured)
	assert.Contains(t, err.Error(), v1alpha1.WebdExternalURLConfigMap)
	assert.Contains(t, err.Error(), "oap install")
}

// TestAwaitWebdReady_TimesOutSayingWhatTheEndpointWasLeftDoing. The bound is
// only half of it: a refusal that says "it did not become ready" and stops has
// told the operator nothing they could act on. The Ready condition's reason and
// message are where the controller puts the actionable half.
//
// The advice follows the REASON the controller recorded and asserts no cause
// the reason does not establish. AuthTokenSecretMissing is also what a failed
// adoption or a failed read of a Secret holding a good token reports, so "the
// tunnel has no credential" is never said; the quoted message says which.
//
// It also follows what happens next. A run that created the endpoint removes
// it on failure, so sending that operator to `kubectl get publicendpoint`
// points at an object that is gone.
//
// Every row runs out the bound rather than ending early: the controller retries
// each of these states and reports none of them as final.
func TestAwaitWebdReady_TimesOutSayingWhatTheEndpointWasLeftDoing(t *testing.T) {
	const (
		missingCredentialClaim = "has no credential"
		inspectEndpoint        = "kubectl get publicendpoint " + WebdName
		undone                 = "This install removes the endpoint it created"
		// nothingLeftClaim is decided before rollback runs, and rollback can
		// leave a credential behind, so the advice must never assert it.
		nothingLeftClaim = "nothing left on the cluster"
		rollbackDefers   = "if the rollback reports something it left in place, that is what remains"
	)
	notReady := func(phase, reason, message string) v1alpha1.PublicEndpointStatus {
		return v1alpha1.PublicEndpointStatus{
			Phase: phase,
			Conditions: []metav1.Condition{{
				Type: v1alpha1.PublicEndpointConditionReady, Status: metav1.ConditionFalse,
				Reason: reason, Message: message,
			}},
		}
	}
	credentialUnusable := notReady(v1alpha1.PublicEndpointPhasePending, v1alpha1.ReasonPublicEndpointAuthTokenMissing,
		"adopt Secret agentprimitives-system/ngrok-authtoken: fixture adoption refusal")
	providerRefused := notReady(v1alpha1.PublicEndpointPhaseFailed, v1alpha1.ReasonPublicEndpointTunnelFailed,
		"open ngrok tunnel to webd: fixture provider refusal")
	cases := []struct {
		name            string
		status          v1alpha1.PublicEndpointStatus
		undoneOnFailure bool
		contains        []string
		notContains     []string
	}{
		{
			name:            "the controller could not use the credential Secret, endpoint created by this run: points at the quoted message and a re-run, asserting no missing credential",
			status:          credentialUnusable,
			undoneOnFailure: true,
			contains: []string{
				v1alpha1.PublicEndpointPhasePending, v1alpha1.ReasonPublicEndpointAuthTokenMissing,
				"fixture adoption refusal", "could not use the credential", "could not be adopted or read",
				NgrokAuthTokenSecret, ngrokAuthTokenEnv, undone, "re-run this install",
			},
			notContains: []string{missingCredentialClaim, inspectEndpoint},
		},
		{
			name:   "the controller could not use the credential Secret, endpoint already there: points at the quoted message and the endpoint",
			status: credentialUnusable,
			contains: []string{
				v1alpha1.ReasonPublicEndpointAuthTokenMissing, "could not use the credential",
				NgrokAuthTokenSecret, inspectEndpoint,
			},
			notContains: []string{missingCredentialClaim, undone},
		},
		{
			name:            "the provider did not open the tunnel, endpoint created by this run: quotes the provider and says to re-run with a valid credential",
			status:          providerRefused,
			undoneOnFailure: true,
			contains: []string{
				v1alpha1.PublicEndpointPhaseFailed, v1alpha1.ReasonPublicEndpointTunnelFailed,
				"fixture provider refusal", "the provider did not open", NgrokAuthTokenSecret, ngrokAuthTokenEnv,
				undone, "re-run this install",
			},
			notContains: []string{missingCredentialClaim, inspectEndpoint},
		},
		{
			name:   "the provider did not open the tunnel, endpoint already there: quotes the provider and points at the endpoint",
			status: providerRefused,
			contains: []string{
				v1alpha1.ReasonPublicEndpointTunnelFailed, "fixture provider refusal", "the provider did not open",
				NgrokAuthTokenSecret, inspectEndpoint,
			},
			notContains: []string{missingCredentialClaim, undone},
		},
		{
			name: "the tunnel is still opening: waits out the bound and makes no claim about the credential",
			status: notReady(v1alpha1.PublicEndpointPhasePending, v1alpha1.ReasonPublicEndpointTunnelOpening,
				"another reconcile is already opening this endpoint's tunnel"),
			undoneOnFailure: true,
			contains:        []string{v1alpha1.PublicEndpointPhasePending, v1alpha1.ReasonPublicEndpointTunnelOpening, undone},
			notContains:     []string{missingCredentialClaim, "the provider did not open", "could not use the credential", inspectEndpoint},
		},
		{
			name:        "the controller has not reconciled it yet: waits out the bound and makes no claim about the credential",
			status:      v1alpha1.PublicEndpointStatus{},
			contains:    []string{"not yet reconciled", inspectEndpoint},
			notContains: []string{missingCredentialClaim, "the provider did not open", "could not use the credential"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pe := &v1alpha1.PublicEndpoint{ObjectMeta: metav1.ObjectMeta{Name: WebdName}, Status: tc.status}
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(pe).Build()

			err := awaitWebdReady(context.Background(), &bytes.Buffer{}, c, publicEndpointPollInterval, 50*time.Millisecond, tc.undoneOnFailure)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "public endpoint")
			assert.Contains(t, err.Error(), "did not publish a URL within")
			assert.NotContains(t, err.Error(), nothingLeftClaim)
			assert.Equal(t, tc.undoneOnFailure, strings.Contains(err.Error(), rollbackDefers),
				"a run that rolls back defers to what the rollback reports")
			for _, want := range tc.contains {
				assert.Contains(t, err.Error(), want)
			}
			for _, unwanted := range tc.notContains {
				assert.NotContains(t, err.Error(), unwanted)
			}
		})
	}
}

// getFunc is interceptor.Funcs' Get.
type getFunc = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error

// throttledAfterFirstRead is a Get that goes through client-go's own rate
// limiter, as every Get of a real client does. Its one token is spent on the
// first read and the next is an hour away, so the second read is refused, or
// held, for as long as any test waits.
func throttledAfterFirstRead() getFunc {
	limiter := flowcontrol.NewTokenBucketRateLimiter(1.0/3600, 1)
	return func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := limiter.Wait(ctx); err != nil {
			return fmt.Errorf("client rate limiter Wait returned an error: %w", err)
		}
		return c.Get(ctx, key, obj, opts...)
	}
}

// TestAwaitWebdReady_ReportsWhatEndedTheWait. Three things can end it short of
// a URL, and each is a different thing for the operator to do next: the bound
// ran out, a read failed, or they pressed Ctrl-C. All three can surface as an
// error from Get, which is how the first was once reported as the second.
func TestAwaitWebdReady_ReportsWhatEndedTheWait(t *testing.T) {
	const refusal = "did not publish a URL within"
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "publicendpoints"}, WebdName, errors.New("fixture denial"))
	failingWith := func(err error) getFunc {
		return func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return err
		}
	}
	// hangsAfterFirstRead answers once, then holds every read until its context
	// ends, as a request in flight does. onHang runs when the hold begins.
	hangsAfterFirstRead := func(onHang func()) getFunc {
		reads := 0
		return func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if reads++; reads == 1 {
				return c.Get(ctx, key, obj, opts...)
			}
			onHang()
			<-ctx.Done()
			return &url.Error{Op: "Get", URL: "https://demo.test", Err: ctx.Err()}
		}
	}

	cases := []struct {
		name        string
		timeout     time.Duration
		get         func(cancel context.CancelFunc) getFunc
		is          error
		contains    []string
		notContains []string
	}{
		{
			name:        "the rate limiter cannot serve a read inside the bound: refusal quoting the last state read",
			timeout:     200 * time.Millisecond,
			get:         func(context.CancelFunc) getFunc { return throttledAfterFirstRead() },
			contains:    []string{refusal, v1alpha1.ReasonPublicEndpointTunnelFailed, "fixture provider refusal", "the provider did not open"},
			notContains: []string{"rate limiter", "context"},
		},
		{
			name:        "the bound cuts a read short: refusal quoting the last state read",
			timeout:     200 * time.Millisecond,
			get:         func(context.CancelFunc) getFunc { return hangsAfterFirstRead(func() {}) },
			contains:    []string{refusal, v1alpha1.ReasonPublicEndpointTunnelFailed, "fixture provider refusal", "the provider did not open"},
			notContains: []string{"context"},
		},
		{
			name:        "a forbidden read before the bound: the read error, at once",
			timeout:     time.Hour,
			get:         func(context.CancelFunc) getFunc { return failingWith(forbidden) },
			is:          forbidden,
			contains:    []string{"get PublicEndpoint " + WebdName, "fixture denial"},
			notContains: []string{refusal},
		},
		{
			name:    "a refused connection before the bound: the read error, at once",
			timeout: time.Hour,
			get: func(context.CancelFunc) getFunc {
				return failingWith(&url.Error{Op: "Get", URL: "https://demo.test", Err: syscall.ECONNREFUSED})
			},
			is:          syscall.ECONNREFUSED,
			contains:    []string{"get PublicEndpoint " + WebdName},
			notContains: []string{refusal},
		},
		{
			name:    "a read that timed out on its own before the bound: the read error, not the refusal",
			timeout: time.Hour,
			get: func(context.CancelFunc) getFunc {
				return failingWith(&url.Error{Op: "Get", URL: "https://demo.test", Err: context.DeadlineExceeded})
			},
			is:          context.DeadlineExceeded,
			contains:    []string{"get PublicEndpoint " + WebdName},
			notContains: []string{refusal},
		},
		{
			name:        "the user cancels during a read: the cancellation, not the refusal",
			timeout:     time.Hour,
			get:         func(cancel context.CancelFunc) getFunc { return hangsAfterFirstRead(cancel) },
			is:          context.Canceled,
			contains:    []string{"stopped waiting for PublicEndpoint " + WebdName},
			notContains: []string{refusal},
		},
		{
			name:    "the user cancels between reads: the cancellation, not the refusal",
			timeout: time.Hour,
			get: func(cancel context.CancelFunc) getFunc {
				return func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					defer cancel()
					return c.Get(ctx, key, obj, opts...)
				}
			},
			is:          context.Canceled,
			contains:    []string{"stopped waiting for PublicEndpoint " + WebdName},
			notContains: []string{refusal},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			pe := &v1alpha1.PublicEndpoint{
				ObjectMeta: metav1.ObjectMeta{Name: WebdName},
				Status: v1alpha1.PublicEndpointStatus{
					Phase: v1alpha1.PublicEndpointPhaseFailed,
					Conditions: []metav1.Condition{{
						Type: v1alpha1.PublicEndpointConditionReady, Status: metav1.ConditionFalse,
						Reason: v1alpha1.ReasonPublicEndpointTunnelFailed, Message: "fixture provider refusal",
					}},
				},
			}
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(pe).
				WithInterceptorFuncs(interceptor.Funcs{Get: tc.get(cancel)}).Build()

			err := awaitWebdReady(ctx, &bytes.Buffer{}, c, time.Millisecond, tc.timeout, false)

			require.Error(t, err)
			if tc.is != nil {
				assert.ErrorIs(t, err, tc.is)
			}
			for _, want := range tc.contains {
				assert.Contains(t, err.Error(), want)
			}
			for _, unwanted := range tc.notContains {
				assert.NotContains(t, err.Error(), unwanted)
			}
		})
	}
}

// TestAwaitWebdReady_ReturnsAsSoonAsTheURLIsPublished, so the bound above is
// about the failing direction and not about the wait always running out.
func TestAwaitWebdReady_ReturnsAsSoonAsTheURLIsPublished(t *testing.T) {
	ctx := context.Background()
	ready := &v1alpha1.PublicEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: WebdName},
		Status: v1alpha1.PublicEndpointStatus{
			Phase: v1alpha1.PublicEndpointPhaseReady,
			URL:   "https://demo-tunnel.demo.test",
		},
	}
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(ready).Build()

	var out bytes.Buffer
	require.NoError(t, awaitWebdReady(ctx, &out, c, publicEndpointPollInterval, time.Minute, false))
	assert.Contains(t, out.String(), "https://demo-tunnel.demo.test",
		"the address is what the caller went and got; say it")
}

// TestAwaitWebdReady_RefusesAnUnboundedWait. Zero is not "forever" and not "do
// not wait": both are silent, and one of them is the hang the bound exists to
// prevent.
func TestAwaitWebdReady_RefusesAnUnboundedWait(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(kube.Scheme).Build()

	err := awaitWebdReady(context.Background(), &bytes.Buffer{}, c, publicEndpointPollInterval, 0, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no bound")
}

// TestIsLoopbackURL is the whole ownership predicate, and the rows that matter
// are the near-misses: webd dispatches on an exact bare-host match, so a host
// that merely BEGINS with a loopback name is a different origin entirely.
func TestIsLoopbackURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{raw: "http://localhost:8080", want: true},
		{raw: "http://127.0.0.1:17080", want: true},
		{raw: "http://[::1]:8080", want: true},
		{raw: "http://127.1.2.3:8080", want: true},
		{raw: "https://webd.demo.test", want: false},
		{raw: "http://localhost.demo.test", want: false},
		{raw: "https://demo-tunnel.ngrok.app", want: false},
		{raw: "", want: false},
		{raw: "not a url at all", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.want, isLoopbackURL(tc.raw))
		})
	}
}

// webdTargetingEndpoint is an endpoint that owns webd's external URL, under a
// name the caller picks — because the refusal must key on the TARGET and not on
// this package's own WebdName.
func webdTargetingEndpoint(name string) *v1alpha1.PublicEndpoint {
	return &v1alpha1.PublicEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.PublicEndpointSpec{
			Target: v1alpha1.PublicEndpointTarget{
				Namespace: cloud.WebdServiceNamespace,
				Service:   cloud.WebdServiceName,
				Port:      cloud.WebdServicePort,
			},
			Provider: tunnelProviderNgrok,
			LocalURL: demoLocalURL,
		},
	}
}

// TestRefuseWebdEndpointWhenURLIsClaimed_RefusesAnEndpointFromAnEarlierInstall
// is the re-install `oap install`'s creation decision structurally cannot see:
// it reads install's own flags to answer "do I create one", and an endpoint
// left by a previous run is not one of its inputs.
//
// The failure it produces is a SUCCESSFUL install. The Gateway, the certificate
// and the real hostnames all land, and the still-live PublicEndpoint controller
// re-applies the tunnel's address over the two ConfigMap keys under
// ForceOwnership on its next reconcile, with nothing said.
func TestRefuseWebdEndpointWhenURLIsClaimed_RefusesAnEndpointFromAnEarlierInstall(t *testing.T) {
	cases := []struct {
		name         string
		endpointName string
		claimedBy    string
	}{
		{
			name:         "--trusted-hostname over install's own endpoint: refused, naming both",
			endpointName: WebdName,
			claimedBy:    "--trusted-hostname",
		},
		{
			name:         "--manual-webd-routing over a hand-made endpoint: refused by TARGET, not by name",
			endpointName: "demo-operator-made",
			claimedBy:    "--manual-webd-routing",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).
				WithObjects(webdTargetingEndpoint(tc.endpointName)).Build()

			err := RefuseWebdEndpointWhenURLIsClaimed(ctx, &bytes.Buffer{}, c, tc.claimedBy)

			require.Error(t, err, "two owners of one address is the failure, not a state to install into")
			assert.Contains(t, err.Error(), tc.endpointName, "the refusal must name what is in the way")
			assert.Contains(t, err.Error(), tc.claimedBy, "and the flag that claimed the address")
			assert.Contains(t, err.Error(), "kubectl delete publicendpoint "+tc.endpointName,
				"and how to remove it, since this refuses rather than tearing down a live tunnel itself")

			var got v1alpha1.PublicEndpointList
			require.NoError(t, c.List(ctx, &got))
			assert.Len(t, got.Items, 1, "a refusal deletes nothing")
		})
	}
}

// TestRefuseWebdEndpointWhenURLIsClaimed_PassesWhenNothingOwnsTheURL is the
// control: a refusal that fired on every install with a hostname would break
// every first install, which is the overwhelmingly common case.
func TestRefuseWebdEndpointWhenURLIsClaimed_PassesWhenNothingOwnsTheURL(t *testing.T) {
	cases := []struct {
		name string
		objs []client.Object
	}{
		{name: "no endpoints at all: the first install of a hostname cluster"},
		{
			name: "an endpoint tunnelling something else: not webd's URL to own",
			objs: []client.Object{&v1alpha1.PublicEndpoint{
				ObjectMeta: metav1.ObjectMeta{Name: "demo-dashboard-tunnel"},
				Spec: v1alpha1.PublicEndpointSpec{
					Target: v1alpha1.PublicEndpointTarget{
						Namespace: "demo-observability",
						Service:   "demo-dashboard",
						Port:      3000,
					},
					Provider: tunnelProviderNgrok,
					LocalURL: demoLocalURL,
				},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(kube.Scheme).WithObjects(tc.objs...).Build()

			var out bytes.Buffer
			require.NoError(t, RefuseWebdEndpointWhenURLIsClaimed(
				context.Background(), &out, c, "--trusted-hostname"))
			assert.Contains(t, out.String(), "--trusted-hostname",
				"the answer to who owns the URL is said out loud either way")
		})
	}
}
