// Package publicendpoint is the ONE door through which `oap` creates the
// cluster's PublicEndpoint.
//
// It is a package of its own rather than a helper inside one command, because
// three command families need it and none of them is the others' parent:
// `oap install` creates the endpoint at install time on a kind whose policy
// says so, `oap agent install` creates one on demand when a bundle declares a
// channel that receives webhooks, and `oap desktop` creates one on boot when
// such a channel is already wired. A door living in installcmd would make
// `oap agent install` import the whole platform installer to reach one
// function.
//
// EVERY creation path goes through EnsureWebd, whose first statement is
// cloud.CheckPublicEndpointAllowed — and
// TestEveryPublicEndpointCreationGoesThroughTheCheckedHelper enforces that
// structurally, by refusing to let any other file under cmd/ or internal/ so
// much as NAME the type.
package publicendpoint

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/authzed/openagentprimitives/cmd/oap/internal/cliout"
	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
)

const (
	// WebdName is the cluster's one PublicEndpoint for webd. Fixed rather than
	// generated: the CR is cluster-scoped and describes the cluster's own front
	// door, so a second one is a mistake to be overwritten on re-install, not a
	// new endpoint.
	WebdName = "webd"

	// NgrokAuthTokenSecret / -Key name where the ngrok provider's credential
	// lives. The operator reads it directly; it is never plumbed into a second
	// workload.
	NgrokAuthTokenSecret = "ngrok-authtoken"
	NgrokAuthTokenKey    = "token"

	// ngrokAuthTokenEnv is the env var the ngrok agent SDK conventionally
	// reads. The creation path forwards it into the Secret when it is set, so
	// an operator who already exports it needs no separate step to get a
	// tunnel.
	ngrokAuthTokenEnv = "NGROK_AUTHTOKEN"

	// tunnelProviderNgrok is the registered localtunnel provider named on the
	// CR. It is a registry key, resolved by the operator
	// (pkg/web/localtunnel/registry) — nothing here dispatches on it.
	tunnelProviderNgrok = "ngrok"
)

// TokenPrompter asks an operator for the tunnel provider's credential. An
// empty answer means they declined; nil means there is nobody to ask — the
// desktop boots with no terminal, and `oap install` runs inside a progress
// checklist that owns the screen. Both fall back to the environment.
//
// A function rather than a flag so this package stays a leaf and never imports
// the terminal stack.
type TokenPrompter func(ctx context.Context) (string, error)

// WebdOnDemandPlan is the read-only decision for a later on-demand endpoint
// execution. The credential stays private and diagnostic formatting never
// includes it.
type WebdOnDemandPlan struct {
	ensure           bool
	token            string
	replacesLocalURL bool
	// noCredential is the unattended half of !ensure: nothing on the cluster
	// or in the environment holds a tunnel credential, and there was nobody to
	// ask for one. See MissingCredential.
	noCredential bool
}

// writtenPrerequisite is one object an Apply wrote, and enough about the write
// for Rollback to take back exactly that and nothing else.
type writtenPrerequisite struct {
	kind            string
	name, namespace string
	uid             types.UID
	// credential is set for the tunnel credential Secret only, and is how
	// Rollback tells its own write from anything that happened afterwards.
	credential *writtenCredential
}

// writtenCredential is what one run did to the tunnel credential Secret.
//
// It holds a digest of the value, never the value: a receipt outlives the
// Apply that produced it and is formatted into diagnostics, and "is the key
// still what this run wrote" is the only question Rollback asks of it.
type writtenCredential struct {
	// filled is true when the Secret was already on the cluster holding no
	// token and this run wrote one into it. Rollback then empties the key
	// again rather than deleting an object it did not create.
	filled bool
	// keyWasPresent records, for a filled Secret, that the key existed with an
	// empty value, so undoing the fill restores that rather than removing the
	// key.
	keyWasPresent bool
	valueDigest   [sha256.Size]byte
}

// holds reports whether value is exactly what this run wrote.
func (w *writtenCredential) holds(value []byte) bool {
	digest := sha256.Sum256(value)
	return subtle.ConstantTimeCompare(digest[:], w.valueDigest[:]) == 1
}

// AppliedWebdOnDemand is the recoverable receipt for Kubernetes prerequisites
// written while resolving graph channels. It retains object identity and a
// digest of the credential this run wrote, never the tunnel credential itself.
type AppliedWebdOnDemand struct {
	written []writtenPrerequisite
}

func (a AppliedWebdOnDemand) String() string {
	return fmt.Sprintf("AppliedWebdOnDemand{written:%d}", len(a.written))
}

func (a AppliedWebdOnDemand) GoString() string { return a.String() }

// recordObserved adds obj to the receipt after confirming it is still the
// object this run wrote. credential is nil for anything but the tunnel
// credential Secret.
func (a *AppliedWebdOnDemand) recordObserved(ctx context.Context, c client.Client, kind string, wrote client.Object, credential *writtenCredential) error {
	if a == nil || wrote == nil {
		return nil
	}
	observed, err := prerequisiteObject(kind, wrote.GetNamespace(), wrote.GetName())
	if err != nil {
		return err
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(wrote), observed); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		// Retain the identity the write returned. Its UID is what rollback's
		// precondition is made of, so cleanup still cannot widen to a
		// replacement object.
		a.record(kind, wrote, credential)
		return fmt.Errorf("observe written %s %s/%s for rollback: %w",
			kind, wrote.GetNamespace(), wrote.GetName(), err)
	}
	if wrote.GetUID() != "" && observed.GetUID() != wrote.GetUID() {
		return fmt.Errorf("observe written %s %s/%s for rollback: object was replaced before it could be recorded",
			kind, wrote.GetNamespace(), wrote.GetName())
	}
	a.record(kind, observed, credential)
	return nil
}

func (a *AppliedWebdOnDemand) record(kind string, obj client.Object, credential *writtenCredential) {
	if a == nil || obj == nil {
		return
	}
	a.written = append(a.written, writtenPrerequisite{
		kind: kind, name: obj.GetName(), namespace: obj.GetNamespace(), uid: obj.GetUID(),
		credential: credential,
	})
}

func prerequisiteObject(kind, namespace, name string) (client.Object, error) {
	switch kind {
	case "PublicEndpoint":
		return &v1alpha1.PublicEndpoint{ObjectMeta: metav1.ObjectMeta{Name: name}}, nil
	case "Secret":
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}, nil
	default:
		return nil, fmt.Errorf("endpoint prerequisite: unsupported kind %q", kind)
	}
}

// Rollback takes back only what the Apply that produced this receipt wrote. A
// UID precondition on every delete keeps cleanup from removing an object
// another actor put there under the same name.
//
// The endpoint is identified by UID alone. Its controller adds a finalizer and
// rewrites status on every transition, including each retry of a tunnel the
// provider will not open, so requiring it to be unchanged would make rollback
// succeed only when the controller happened to be idle. The credential Secret
// is held to more than identity — see rollbackCredential.
//
// Anything left in place is reported in the returned error, never dropped: a
// credential that survives a failed install decides what the next run does.
func (a *AppliedWebdOnDemand) Rollback(ctx context.Context, c client.Client) error {
	if a == nil {
		return nil
	}
	var errs []error
	for i := len(a.written) - 1; i >= 0; i-- {
		written := a.written[i]
		if written.credential != nil {
			if err := rollbackCredential(ctx, c, written); err != nil {
				errs = append(errs, fmt.Errorf("rollback endpoint prerequisite: %w", err))
			}
			continue
		}
		obj, err := prerequisiteObject(written.kind, written.namespace, written.name)
		if err != nil {
			errs = append(errs, fmt.Errorf("rollback endpoint prerequisite: %w", err))
			continue
		}
		err = c.Delete(ctx, obj, client.Preconditions{UID: &written.uid})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("rollback endpoint prerequisite: delete %s %s/%s: %w",
				written.kind, written.namespace, written.name, err))
		}
	}
	return errors.Join(errs...)
}

// credentialRollbackAttempts bounds how often rollbackCredential re-reads the
// Secret after losing a write race. Each loss means somebody wrote to it
// between this run's read and its write; a few are the controller's metadata
// and one more read settles it, and a Secret that keeps moving is reported
// rather than chased.
const credentialRollbackAttempts = 4

// rollbackCredential undoes this run's write to the tunnel credential Secret:
// it deletes a Secret this run created, and empties the key of one it filled
// in. It does either only while the Secret is the same object AND the key
// still holds exactly the value this run wrote.
//
// THE VALUE IS THE TEST, not the resourceVersion. The endpoint's controller
// adopts this Secret on its first reconcile — a label and an owner annotation —
// so its version always moves after this run wrote it, and a version pin
// refused every rollback on a real cluster. That left a credential the provider
// had just turned down on the cluster, where the next run prefers it to a
// corrected one in the environment. Metadata is not what this run is taking
// back; the token is. A key holding anything else was changed by a person, and
// their credential is left where they put it.
//
// Read, compare, then write under the version just read. The precondition is
// what makes the comparison mean something: without it a token rotated by hand
// between the read and the delete would be destroyed on the strength of a
// value that was no longer there. A conflict re-reads and re-compares.
//
// The value is never formatted into an error or a log line.
func rollbackCredential(ctx context.Context, c client.Client, written writtenPrerequisite) error {
	key := types.NamespacedName{Namespace: written.namespace, Name: written.name}
	leftInPlace := func(why string) error {
		return fmt.Errorf("Secret %s/%s was left in place: %s. A token stored there is used in preference to %s "+
			"on the next run", written.namespace, written.name, why, ngrokAuthTokenEnv)
	}
	for attempt := 0; attempt < credentialRollbackAttempts; attempt++ {
		var sec corev1.Secret
		if err := c.Get(ctx, key, &sec); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("get Secret %s/%s: %w", written.namespace, written.name, err)
		}
		if sec.UID != written.uid {
			return leftInPlace("it is not the object this install wrote to, so another actor replaced it")
		}
		if !written.credential.holds(sec.Data[NgrokAuthTokenKey]) {
			return leftInPlace(fmt.Sprintf("its %q is no longer the value this install wrote, so someone changed it",
				NgrokAuthTokenKey))
		}

		var err error
		if written.credential.filled {
			if written.credential.keyWasPresent {
				sec.Data[NgrokAuthTokenKey] = []byte{}
			} else {
				delete(sec.Data, NgrokAuthTokenKey)
			}
			// Update carries the version just read, so it is refused if the
			// Secret moved since the comparison above.
			err = c.Update(ctx, &sec)
		} else {
			err = c.Delete(ctx, &sec, client.Preconditions{UID: &written.uid, ResourceVersion: &sec.ResourceVersion})
		}
		switch {
		case err == nil, apierrors.IsNotFound(err):
			return nil
		case apierrors.IsConflict(err):
			continue
		default:
			return fmt.Errorf("undo the write to Secret %s/%s: %w", written.namespace, written.name, err)
		}
	}
	return leftInPlace(fmt.Sprintf("it changed on each of %d attempts to undo this install's write",
		credentialRollbackAttempts))
}

func (p WebdOnDemandPlan) String() string {
	return fmt.Sprintf("WebdOnDemandPlan{ensure:%t, credential:%t}", p.ensure, p.token != "")
}

func (p WebdOnDemandPlan) GoString() string { return p.String() }

// NeedsReadyURL reports whether execution will ensure and wait for the
// endpoint. A false result means the operator declined a missing credential,
// an unattended run had none to use, or webd already has another
// public-address owner.
func (p WebdOnDemandPlan) NeedsReadyURL() bool { return p.ensure }

// ReplacesLocalURL reports that the URL observed during planning is only the
// machine-local address. A caller must either defer that wizard answer until
// Apply publishes the tunnel URL, or ask the operator for a public URL when
// they declined the tunnel credential.
func (p WebdOnDemandPlan) ReplacesLocalURL() bool { return p.replacesLocalURL }

// MissingCredential is non-empty exactly when no tunnel was planned because
// the run had no credential to open one with and nobody to ask for one, and it
// says where a credential goes. It is empty for an operator who was asked and
// declined: they made a choice, and the wizard asks them for an address
// instead.
//
// It reports the credential and nothing about the endpoint. This plan is also
// what a run gets when a PublicEndpoint already exists and is not Ready, so
// "no tunnel was opened" would be a claim about an object the message has not
// looked at. And the environment variable is "empty or unset" rather than
// "not set": a whitespace-only value is trimmed to nothing before it is used.
//
// A caller with nobody at the terminal reports it rather than waiting. An
// endpoint with no credential sits at Pending/AuthTokenSecretMissing for as
// long as it exists, so the bounded wait could only ever run out, and it would
// do so on behalf of a channel flow that an unattended run does not enter.
func (p WebdOnDemandPlan) MissingCredential() string {
	if !p.noCredential {
		return ""
	}
	return fmt.Sprintf("this cluster has no public address a webhook provider can deliver to, and this run has "+
		"no usable tunnel credential: Secret %s/%s holds no %q and %s is empty or unset, and nobody is at this "+
		"terminal to ask. Export %s and re-run this install to open the tunnel, or re-run it at a terminal, "+
		"where it asks",
		cloud.WebdServiceNamespace, NgrokAuthTokenSecret, NgrokAuthTokenKey, ngrokAuthTokenEnv, ngrokAuthTokenEnv)
}

// SensitiveValues returns execution-only values for registration with the
// caller's redactor. Callers must not render or serialize them.
func (p WebdOnDemandPlan) SensitiveValues() []string {
	if p.token == "" {
		return nil
	}
	return []string{p.token}
}

// PrepareWebdOnDemand performs only reads and collects the credential choice
// needed by a later Apply. It never creates or updates Kubernetes objects.
func PrepareWebdOnDemand(ctx context.Context, c client.Client, strat cloud.Strategy, ask TokenPrompter) (WebdOnDemandPlan, error) {
	if err := cloud.CheckPublicEndpointAllowed(strat); err != nil {
		return WebdOnDemandPlan{}, err
	}

	var existing v1alpha1.PublicEndpoint
	err := c.Get(ctx, types.NamespacedName{Name: WebdName}, &existing)
	switch {
	case err == nil && existing.Status.Phase == v1alpha1.PublicEndpointPhaseReady && strings.TrimSpace(existing.Status.URL) != "":
		return WebdOnDemandPlan{ensure: true}, nil
	case err == nil:
		// A pending endpoint can be completed by a credential collected below.
	case apierrors.IsNotFound(err):
		var cm corev1.ConfigMap
		key := types.NamespacedName{Namespace: cloud.WebdServiceNamespace, Name: v1alpha1.WebdExternalURLConfigMap}
		if err := c.Get(ctx, key, &cm); err != nil {
			if apierrors.IsNotFound(err) {
				return WebdOnDemandPlan{}, fmt.Errorf("ConfigMap %s/%s not found, so there is no local address to give PublicEndpoint %s — run `oap install` first",
					cloud.WebdServiceNamespace, v1alpha1.WebdExternalURLConfigMap, WebdName)
			}
			return WebdOnDemandPlan{}, fmt.Errorf("get configmap %s/%s: %w", cloud.WebdServiceNamespace, v1alpha1.WebdExternalURLConfigMap, err)
		}
		if !isLoopbackURL(cm.Data[v1alpha1.WebdTrustedURLKey]) {
			return WebdOnDemandPlan{}, nil
		}
	default:
		return WebdOnDemandPlan{}, fmt.Errorf("get PublicEndpoint %s: %w", WebdName, err)
	}

	token, available, err := planNgrokAuthToken(ctx, c, ask)
	if err != nil {
		return WebdOnDemandPlan{}, err
	}
	if !available {
		return WebdOnDemandPlan{replacesLocalURL: true, noCredential: ask == nil}, nil
	}
	return WebdOnDemandPlan{ensure: true, token: token, replacesLocalURL: true}, nil
}

func planNgrokAuthToken(ctx context.Context, c client.Client, ask TokenPrompter) (string, bool, error) {
	var existing corev1.Secret
	key := types.NamespacedName{Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret}
	err := c.Get(ctx, key, &existing)
	switch {
	case err == nil && len(existing.Data[NgrokAuthTokenKey]) > 0:
		return "", true, nil
	case err == nil, apierrors.IsNotFound(err):
		// Collect below without writing the present or absent Secret.
	default:
		return "", false, fmt.Errorf("get secret %s/%s: %w", cloud.WebdServiceNamespace, NgrokAuthTokenSecret, err)
	}
	token := strings.TrimSpace(os.Getenv(ngrokAuthTokenEnv))
	if token == "" && ask != nil {
		var askErr error
		token, askErr = ask(ctx)
		if askErr != nil {
			return "", false, fmt.Errorf("ask for the %s: %w", ngrokAuthTokenEnv, askErr)
		}
		token = strings.TrimSpace(token)
	}
	if token == "" {
		// Declined, or nobody to ask. Neither plans an endpoint, because
		// without a credential it never leaves Pending and the wait for it can
		// only run out. They are not the same answer, though: an unattended
		// run made no decision to stay private, so PrepareWebdOnDemand records
		// which one this was and the caller says so (MissingCredential).
		return "", false, nil
	}
	return token, true, nil
}

// Apply materializes the prepared credential, creates the endpoint when
// needed, and waits for its machine-derived public URL. It asks no questions.
func (p WebdOnDemandPlan) Apply(ctx context.Context, out io.Writer, c client.Client, strat cloud.Strategy, timeout time.Duration) (*AppliedWebdOnDemand, error) {
	receipt := &AppliedWebdOnDemand{}
	if !p.ensure {
		return receipt, nil
	}
	if p.token != "" {
		fixed := func(context.Context) (string, error) { return p.token, nil }
		sec, wrote, err := ensureNgrokAuthTokenSecretTracked(ctx, out, c, fixed)
		var observeErr error
		if wrote != nil {
			observeErr = receipt.recordObserved(ctx, c, "Secret", sec, wrote)
		}
		if err != nil || observeErr != nil {
			return receipt, errors.Join(err, observeErr)
		}
	}
	created, err := ensureWebdOnDemandReadyTracked(ctx, out, c, strat, timeout, nil)
	var observeErr error
	if created != nil {
		observeErr = receipt.recordObserved(ctx, c, "PublicEndpoint", created, nil)
	}
	return receipt, errors.Join(err, observeErr)
}

// EnsureWebd creates the cluster's one PublicEndpoint for webd, pointing
// spec.localURL at localURL — the address webd answers on from the host while
// no tunnel is up.
//
// THIS IS THE ONLY DOOR. Every path that creates a PublicEndpoint goes through
// here, so that cloud.CheckPublicEndpointAllowed is asked before anything is
// written, on every path, without each caller having to remember. `oap install`
// is one caller (a kind whose policy says CreatedAtInstall); the on-demand
// paths below are the others, and they need a localURL only they know — the
// desktop app binds 127.0.0.1 on a port it picks at runtime, where install
// binds localhost:8080. webd dispatches on an exact bare-host match, so there
// is no defaulting either of those; the caller supplies it.
//
// It also materializes the provider credential the endpoint references. That
// belongs INSIDE this function, after the check, rather than beside its call
// site: a Secret written before the refusal drops an ngrok token into a cluster
// that then refuses to open any tunnel with it, and no guard would catch that —
// the AST guard watches for PublicEndpoint construction, not for Secrets.
// Behind the check, the credential cannot outlive the refusal.
//
// Idempotent by create-if-absent: an existing endpoint is left exactly as it
// is, including a reservedDomain or a provider an operator edited by hand. A
// re-install must not stomp a live tunnel's spec.
func EnsureWebd(ctx context.Context, out io.Writer, c client.Client, strat cloud.Strategy, localURL string, ask TokenPrompter) error {
	_, err := ensureWebdTracked(ctx, out, c, strat, localURL, ask)
	return err
}

func ensureWebdTracked(ctx context.Context, out io.Writer, c client.Client, strat cloud.Strategy, localURL string, ask TokenPrompter) (*v1alpha1.PublicEndpoint, error) {
	if err := cloud.CheckPublicEndpointAllowed(strat); err != nil {
		return nil, err
	}
	if localURL == "" {
		return nil, fmt.Errorf("cannot create PublicEndpoint %q: localURL is empty, and it is not defaulted — "+
			"webd dispatches on an exact host match, so a guessed address 404s every route",
			WebdName)
	}
	if err := ensureNgrokAuthTokenSecret(ctx, out, c, ask); err != nil {
		return nil, err
	}

	var existing v1alpha1.PublicEndpoint
	err := c.Get(ctx, types.NamespacedName{Name: WebdName}, &existing)
	if err == nil {
		cliout.Info(out, "  PublicEndpoint %s exists, leaving its spec alone", WebdName)
		return nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get PublicEndpoint %s: %w", WebdName, err)
	}

	pe := &v1alpha1.PublicEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: WebdName},
		Spec: v1alpha1.PublicEndpointSpec{
			Target: v1alpha1.PublicEndpointTarget{
				Namespace: cloud.WebdServiceNamespace,
				Service:   cloud.WebdServiceName,
				Port:      cloud.WebdServicePort,
			},
			Provider: tunnelProviderNgrok,
			AuthTokenRef: v1alpha1.ClusterSecretKeyRef{
				Namespace: cloud.WebdServiceNamespace,
				Name:      NgrokAuthTokenSecret,
				Key:       NgrokAuthTokenKey,
			},
			LocalURL: localURL,
		},
	}
	if err := c.Create(ctx, pe); err != nil {
		return nil, fmt.Errorf("create PublicEndpoint %s: %w", WebdName, err)
	}
	cliout.Info(out, "  created PublicEndpoint %s (target %s/%s, provider %s, local URL %s)",
		WebdName, cloud.WebdServiceNamespace, cloud.WebdServiceName,
		tunnelProviderNgrok, localURL)
	return pe, nil
}

// RefuseWebdEndpointWhenURLIsClaimed refuses an install whose routing flags
// have already spoken for webd's external URL while an endpoint that owns that
// URL is still on the cluster. claimedBy names the flag doing the claiming, so
// the refusal reads as an answer to "who owns this address".
//
// WHY THIS IS A SEPARATE QUESTION FROM "SHALL I CREATE ONE". `oap install`'s
// creation decision can only see its own flags — it asks whether install
// creates an endpoint, not whether one is already there. So
// `oap install --cluster-kind=local` followed later by
// `oap install --cluster-kind=local --trusted-hostname=h` provisions a Gateway
// and a certificate, writes the real https:// hosts into the two ConfigMap
// keys, reports success — and the first install's PublicEndpoint controller
// re-applies its own value over them under ForceOwnership on its next
// reconcile. Nothing errors. That is exactly the outcome the create decision
// argues at length to prevent, arriving by the door it cannot see.
//
// A REFUSAL, NOT A DELETE. Deleting would tear down a live tunnel — and, with
// the finalizer's ConfigMap cleanup, blank the very keys the Gateway path is
// about to fill — as a side effect of an install flag, silently. Which of the
// two owns the address is the operator's call, so this says what is in the way
// and what removes it.
//
// It asks about the TARGET, not the name: the controller writes webd's external
// URL for any endpoint targeting webd, so a hand-made one under another name
// claims the keys just as hard as the one this package creates.
func RefuseWebdEndpointWhenURLIsClaimed(ctx context.Context, out io.Writer, c client.Client, claimedBy string) error {
	var endpoints v1alpha1.PublicEndpointList
	if err := c.List(ctx, &endpoints); err != nil {
		if meta.IsNoMatchError(err) {
			// No PublicEndpoint CRD on this cluster — an install predating the
			// type. Nothing can own the URL, so there is nothing to refuse.
			return nil
		}
		return fmt.Errorf("list PublicEndpoints to find out who owns webd's external URL: %w", err)
	}
	var owners []string
	for i := range endpoints.Items {
		e := &endpoints.Items[i]
		if cloud.IsWebdTarget(e.Spec.Target.Namespace, e.Spec.Target.Service) {
			owners = append(owners, e.Name)
		}
	}
	if len(owners) == 0 {
		cliout.Info(out, "  no PublicEndpoint targets webd, so %s owns its external URL", claimedBy)
		return nil
	}
	return fmt.Errorf(
		"%s claims webd's external URL, but PublicEndpoint %s already owns it: that endpoint's controller "+
			"re-applies the tunnel's address into ConfigMap %s/%s on every reconcile, so this install would "+
			"provision a Gateway, write the real hostnames, report success, and be overwritten minutes later "+
			"with nobody told. Exactly one of the two may own the address. To keep the tunnel, re-run without "+
			"%s; to move to the hostname, delete the endpoint first (`kubectl delete publicendpoint %s`) and "+
			"re-run — deleting it here would tear down a live tunnel as a side effect of a flag",
		claimedBy, strings.Join(owners, ", "),
		cloud.WebdServiceNamespace, v1alpha1.WebdExternalURLConfigMap,
		claimedBy, strings.Join(owners, " "))
}

// EnsureWebdOnDemand creates the endpoint for a cluster kind whose policy says
// a tunnel is opened only when something needs one — `desktop` today. It
// reports whether an endpoint is now in place for webd, so a caller that goes
// on to wait for a public URL knows whether there is anything to wait for.
//
// It answers on its own the two questions the install-time path answers from
// its flags, because neither flag is in reach here: `oap agent install` and the
// desktop's own boot run long after `oap install` returned.
//
//  1. WHERE IS WEBD REACHABLE LOCALLY? spec.localURL is required and
//     deliberately not defaulted, and neither caller can know it — the desktop
//     binds 127.0.0.1 on a port it picks at runtime. The answer is already on
//     the cluster: webd's external-URL ConfigMap holds the address webd is
//     reachable at right now, which is precisely what spec.localURL means while
//     no tunnel is up.
//
//  2. DOES ANYTHING ELSE ALREADY OWN THAT URL? This is
//     webdExternalURLHasAnotherOwner's question, asked of the cluster rather
//     than of install's flags. A desktop whose cluster was installed with
//     --trusted-hostname has a Gateway, a certificate and a real https:// host
//     in those keys; an endpoint created here would hand them to a controller
//     that re-applies them under ForceOwnership every reconcile, rewriting a
//     working public hostname to a loopback address. A non-loopback value is
//     that ownership, and it is also good news for the caller: a cluster with a
//     real external host already has an address a webhook provider can deliver
//     to, so there is nothing to open.
//
// An EXISTING endpoint short-circuits both questions. By then the controller
// owns the ConfigMap and the value in it is the tunnel's own public URL, which
// would read as "another owner" to question 2 and stand this path down against
// its own endpoint.
func EnsureWebdOnDemand(ctx context.Context, out io.Writer, c client.Client, strat cloud.Strategy, ask TokenPrompter) (bool, error) {
	ensured, _, err := ensureWebdOnDemandTracked(ctx, out, c, strat, ask)
	return ensured, err
}

func ensureWebdOnDemandTracked(ctx context.Context, out io.Writer, c client.Client, strat cloud.Strategy, ask TokenPrompter) (bool, *v1alpha1.PublicEndpoint, error) {
	// Asked here as well as inside EnsureWebd, and not because a write could
	// otherwise slip past: nothing below writes before that call. It is for the
	// MESSAGE. A kind that may never carry a tunnel would otherwise be told its
	// external-URL ConfigMap is missing, or that webd is already reachable —
	// true sentences about the wrong question.
	if err := cloud.CheckPublicEndpointAllowed(strat); err != nil {
		return false, nil, err
	}

	var existing v1alpha1.PublicEndpoint
	err := c.Get(ctx, types.NamespacedName{Name: WebdName}, &existing)
	if err == nil {
		cliout.Info(out, "  PublicEndpoint %s already exists", WebdName)
		return true, nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, nil, fmt.Errorf("get PublicEndpoint %s: %w", WebdName, err)
	}

	var cm corev1.ConfigMap
	key := types.NamespacedName{Namespace: cloud.WebdServiceNamespace, Name: v1alpha1.WebdExternalURLConfigMap}
	if err := c.Get(ctx, key, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil, fmt.Errorf("ConfigMap %s/%s not found, so there is no local address to give PublicEndpoint %s — run `oap install` first",
				cloud.WebdServiceNamespace, v1alpha1.WebdExternalURLConfigMap, WebdName)
		}
		return false, nil, fmt.Errorf("get configmap %s/%s: %w", cloud.WebdServiceNamespace, v1alpha1.WebdExternalURLConfigMap, err)
	}

	localURL := cm.Data[v1alpha1.WebdTrustedURLKey]
	if !isLoopbackURL(localURL) {
		// Both non-loopback shapes are somebody else's, and they are worth
		// telling apart: a real host is an address that already works, while an
		// empty value is an install that provisioned a Gateway whose URL has
		// not landed yet — and a webhook registered against either of those is
		// this pass's business, not this function's.
		if localURL == "" {
			cliout.Info(out, "  %s/%s carries no %s yet, so webd's external URL is spoken for by the Gateway `oap install --trusted-hostname` provisioned; no tunnel opened",
				cloud.WebdServiceNamespace, v1alpha1.WebdExternalURLConfigMap, v1alpha1.WebdTrustedURLKey)
		} else {
			cliout.Info(out, "  webd is already reachable at %s, so no tunnel is opened", localURL)
		}
		return false, nil, nil
	}

	created, err := ensureWebdTracked(ctx, out, c, strat, localURL, ask)
	if err != nil {
		return false, created, err
	}
	return true, created, nil
}

// ensureWebdOnDemandReadyTracked is EnsureWebdOnDemand plus a BOUNDED wait for
// the endpoint to publish a public URL, for the caller that cannot go on
// without one: a channel wizard registers its webhook with a third party, and
// an address that is not live yet is an address that gets registered wrong.
//
// The bound is the point. An endpoint whose tunnel cannot open never reaches
// Ready, so an unbounded wait would hang `oap agent install` with nothing on
// screen. The refusal says which endpoint, how long it waited, what state it
// was left in, and what to do.
//
// It returns the endpoint when this call created it, so the caller can undo
// exactly that.
func ensureWebdOnDemandReadyTracked(ctx context.Context, out io.Writer, c client.Client, strat cloud.Strategy, timeout time.Duration, ask TokenPrompter) (*v1alpha1.PublicEndpoint, error) {
	ensured, created, err := ensureWebdOnDemandTracked(ctx, out, c, strat, ask)
	if err != nil || !ensured {
		return created, err
	}
	// A caller that gets an endpoint back from here undoes it when this fails
	// (AppliedWebdOnDemand.Rollback), so the refusal must not send the operator
	// to inspect an object that is about to be gone.
	return created, awaitWebdReady(ctx, out, c, timeout, created != nil)
}

// publicEndpointPollInterval is how often the wait re-reads the endpoint.
// The controller writes status once per reconcile, so a tighter loop only
// re-reads the same object.
const publicEndpointPollInterval = 2 * time.Second

// awaitWebdReady polls until the endpoint publishes a URL, until timeout runs
// out, or until ctx ends.
//
// timeout is the whole bound: every read runs under the wait's own deadline, so
// a read still in flight when it passes is cut off there and the call returns
// at timeout, not after it. A ctx that ends first is reported as itself, not as
// the endpoint failing to publish within timeout.
//
// A non-positive timeout is refused rather than treated as "forever" or as "do
// not wait": both are silent, and one of them is the hang this bound exists to
// prevent.
//
// undoneOnFailure says the endpoint was created by this run and is removed when
// the run fails, which changes what the refusal can usefully tell the operator
// to do next — see notReadyAdvice.
func awaitWebdReady(ctx context.Context, out io.Writer, c client.Client, timeout time.Duration, undoneOnFailure bool) error {
	if timeout <= 0 {
		return fmt.Errorf("cannot wait for the public endpoint %q: the wait was given no bound (%s)", WebdName, timeout)
	}
	cliout.Info(out, "  waiting up to %s for PublicEndpoint %s to publish a public URL",
		timeout.Round(time.Second), WebdName)

	// What the last poll saw, so the refusal can say what did not happen rather
	// than only that it did not happen in time, and so its advice follows the
	// reason the controller gave rather than a guess at the usual one.
	lastSeen, lastReason := "the endpoint was never read", ""
	// A read that failed as the wait ran out, for a reason other than the wait
	// running out. It is part of the refusal: the advice that follows assumes
	// the endpoint could be read, and an RBAC or apiserver fault says otherwise.
	var lastReadErr error
	pollErr := wait.PollUntilContextTimeout(ctx, publicEndpointPollInterval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			var pe v1alpha1.PublicEndpoint
			err := c.Get(pollCtx, types.NamespacedName{Name: WebdName}, &pe)
			switch {
			case err == nil:
			case apierrors.IsNotFound(err):
				// Deleted from under us between the create and this read.
				// Keep polling and let the bound speak: something else is
				// writing this cluster, and a hard failure here would name
				// the wrong cause.
				lastSeen, lastReason = "the endpoint is no longer on the cluster", ""
				return false, nil
			case isRateLimiterDeadlineRefusal(err):
				// The client declined to wait for a request slot because the
				// wait would pass this read's deadline, which is the wait's
				// own. No request was sent, so there is nothing to report:
				// this poll saw nothing new, and the bound ends the wait.
				return false, nil
			case pollCtx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)):
				// The read was cut off by the wait ending; what ended it is
				// reported once the poll returns.
				return false, nil
			case pollCtx.Err() != nil:
				// A real failure that landed as the wait ran out. Keep it for
				// the refusal rather than dropping it or reporting it bare.
				lastReadErr = err
				return false, nil
			default:
				return false, fmt.Errorf("get PublicEndpoint %s: %w", WebdName, err)
			}
			lastSeen, lastReason, lastReadErr = describePublicEndpointState(&pe), notReadyReason(&pe), nil
			if pe.Status.Phase == v1alpha1.PublicEndpointPhaseReady && pe.Status.URL != "" {
				cliout.Info(out, "  PublicEndpoint %s is Ready at %s", WebdName, pe.Status.URL)
				return true, nil
			}
			return false, nil
		})
	if pollErr == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		// The caller gave up (an interrupt, or its own deadline), not the
		// bound this wait was given.
		return fmt.Errorf("stopped waiting for the public endpoint %q to publish a URL: %w", WebdName, err)
	}
	if !wait.Interrupted(pollErr) {
		return pollErr
	}
	refusal := fmt.Sprintf("the public endpoint %q did not publish a URL within %s (%s); "+
		"without one this cluster has no address a webhook provider can deliver to. %s",
		WebdName, timeout.Round(time.Second), lastSeen, notReadyAdvice(lastReason, undoneOnFailure))
	if lastReadErr != nil {
		return fmt.Errorf("%s. The last read of the endpoint failed, so the state above may be out of date: %w",
			refusal, lastReadErr)
	}
	return errors.New(refusal)
}

// The two halves of the error client-go returns when its client-side rate
// limiter will not wait for a request slot because the wait would pass the
// request's context deadline. Neither half is a typed error: rest.Request
// wraps the limiter's error as "client rate limiter Wait returned an error:
// %w", and golang.org/x/time/rate builds "rate: Wait(n=%d) would exceed
// context deadline" with fmt.Errorf. No request reaches the apiserver.
const (
	clientRateLimiterRefusal = "client rate limiter Wait returned an error: rate: Wait(n="
	rateDeadlineRefusal      = ") would exceed context deadline"
)

// isRateLimiterDeadlineRefusal reports whether err is that refusal. The match
// is deliberately narrow: both halves, in order, with nothing after the second,
// and never an error that carries an apiserver status — a server message that
// happens to quote the same words is a server failure and is reported as one.
func isRateLimiterDeadlineRefusal(err error) bool {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return false
	}
	msg := err.Error()
	i := strings.Index(msg, clientRateLimiterRefusal)
	return i >= 0 && strings.HasSuffix(msg[i:], rateDeadlineRefusal)
}

// notReadyReason is the reason the controller recorded for the endpoint not
// being Ready, or empty when it has recorded none.
func notReadyReason(pe *v1alpha1.PublicEndpoint) string {
	cond := meta.FindStatusCondition(pe.Status.Conditions, v1alpha1.PublicEndpointConditionReady)
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return ""
	}
	return cond.Reason
}

// notReadyAdvice is what to do about a wait that ran out, chosen by the reason
// the controller recorded when the wait ended.
//
// It reads the REASON and never the message. The reason is the controller's own
// closed vocabulary; the message is free text — under TunnelStartFailed it is
// the provider's error, which is not ours to parse and changes without notice.
//
// So no branch asserts a cause the reason does not establish, and each one
// points at the message the refusal has already quoted for the rest:
//
//   - AuthTokenSecretMissing is reported for a missing or empty key, and ALSO
//     when the controller could not adopt or read a Secret that holds a
//     perfectly good token. "The tunnel has no credential" is true of only the
//     first.
//   - TunnelStartFailed is reported for a credential the provider turned down,
//     a provider outage and a session limit alike, and retried in all three.
//
// undoneOnFailure picks the next step. A run that created the endpoint removes
// it, and the credential it wrote, when it fails; telling that operator to
// inspect the endpoint, or to add a token to a Secret nothing will read until
// they re-run, sends them to objects that are gone. An endpoint that was
// already there stays, and so does the pointer to it.
func notReadyAdvice(reason string, undoneOnFailure bool) string {
	secret := fmt.Sprintf("Secret %s/%s (key %q)", cloud.WebdServiceNamespace, NgrokAuthTokenSecret, NgrokAuthTokenKey)
	precedence := fmt.Sprintf("a valid ngrok authtoken goes in %s when that Secret holds one, because a stored token "+
		"is used in preference to %s, and in %s otherwise", secret, ngrokAuthTokenEnv, ngrokAuthTokenEnv)

	var cause, fix string
	switch reason {
	case v1alpha1.ReasonPublicEndpointAuthTokenMissing:
		cause = fmt.Sprintf("The endpoint's controller could not use the credential in %s; the message above says "+
			"whether the key is missing or empty, or the Secret could not be adopted or read.", secret)
		fix = "Fix what it names; if a token is what is missing, " + precedence
	case v1alpha1.ReasonPublicEndpointTunnelFailed:
		cause = "The tunnel has a credential and the provider did not open it; the message above is the provider's."
		fix = "If it turns the credential down, " + precedence
	default:
		cause = "The state above is as far as the endpoint got."
		fix = "The operator's logs say what it was waiting on"
	}
	if undoneOnFailure {
		return fmt.Sprintf("%s This install removes the endpoint it created, and any credential it wrote for it, "+
			"when it fails, so there is nothing left on the cluster to inspect. %s. Then re-run this install",
			cause, fix)
	}
	return fmt.Sprintf("%s %s. Then check `kubectl get publicendpoint %s -o yaml`", cause, fix, WebdName)
}

// describePublicEndpointState renders what an endpoint's status says, for a
// refusal that has to explain a wait that ran out. The Ready condition's reason
// and message are where the controller puts the actionable half (no auth token,
// unknown provider, the provider refused), so a phase alone is not enough.
func describePublicEndpointState(pe *v1alpha1.PublicEndpoint) string {
	phase := pe.Status.Phase
	if phase == "" {
		phase = "not yet reconciled"
	}
	for i := range pe.Status.Conditions {
		cond := pe.Status.Conditions[i]
		if cond.Type != v1alpha1.PublicEndpointConditionReady {
			continue
		}
		if cond.Message != "" {
			return fmt.Sprintf("phase %s, %s: %s", phase, cond.Reason, cond.Message)
		}
		return fmt.Sprintf("phase %s, %s", phase, cond.Reason)
	}
	return "phase " + phase
}

// isLoopbackURL reports whether raw names a loopback host.
//
// That is the shape of every address webd's external-URL ConfigMap carries
// while nothing outside the machine owns it: `oap install` seeds
// http://localhost:8080, and `oap desktop` writes http://127.0.0.1:<port>.
// Anything else — a real https:// host, or an empty value awaiting one — is
// somebody else's answer to where this cluster is reached.
//
// url.Parse + net.ParseIP rather than a prefix test on the string: "localhost"
// and "127.0.0.1" are not the only loopback spellings (::1), and a host that
// merely starts with one of them (http://localhost.demo.test) is not loopback
// at all.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ensureNgrokAuthTokenSecret forwards NGROK_AUTHTOKEN from the invoking shell
// into the Secret the PublicEndpoint references, when it is set and the cluster
// does not already hold a token there.
//
// The env var is the ngrok agent SDK's own convention, so an operator who
// already exports it for other ngrok tooling needs no extra step. Absent, this
// is not an error: the endpoint reports Pending/AuthTokenSecretMissing and
// keeps publishing the local URL until someone supplies a token, which is the
// designed state for a cluster that has not chosen to be public yet.
//
// Called only from EnsureWebd, after its refusal — see there.
//
// A stored token is never overwritten — rotating one is the operator's action
// against a live tunnel, not something a re-install should undo from a stale
// shell. Filling in a Secret that holds no token is not a rotation, so that one
// is written.
func ensureNgrokAuthTokenSecret(ctx context.Context, out io.Writer, c client.Client, ask TokenPrompter) error {
	_, _, err := ensureNgrokAuthTokenSecretTracked(ctx, out, c, ask)
	return err
}

// ensureNgrokAuthTokenSecretTracked also reports what it wrote: the Secret and
// a writtenCredential when this call created the Secret or filled its key, and
// neither when it left the cluster as it found it.
func ensureNgrokAuthTokenSecretTracked(ctx context.Context, out io.Writer, c client.Client, ask TokenPrompter) (*corev1.Secret, *writtenCredential, error) {
	// The cluster answers first: a Secret that HOLDS a token settles the
	// question, so neither the environment nor the operator is consulted.
	// Asking either one here would report a missing credential to a cluster
	// that has a working one, and interrupt an operator who already answered.
	//
	// Holding a token, not merely existing. A Secret created by hand and left
	// unfinished, an External Secrets sync that has not landed a value, a key
	// spelled differently — each of those answered nothing, and reading its
	// presence as an answer suppresses the environment AND the prompt at once.
	// Nothing fails: the endpoint sits at Pending/AuthTokenSecretMissing while
	// this run reports it left a working credential alone, and the one person
	// who could fix it is never asked.
	var existing corev1.Secret
	key := types.NamespacedName{Namespace: cloud.WebdServiceNamespace, Name: NgrokAuthTokenSecret}
	err := c.Get(ctx, key, &existing)
	switch {
	case err == nil && len(existing.Data[NgrokAuthTokenKey]) > 0:
		cliout.Info(out, "  Secret %s/%s already holds a %q, leaving it alone",
			cloud.WebdServiceNamespace, NgrokAuthTokenSecret, NgrokAuthTokenKey)
		return nil, nil, nil
	case err == nil:
		// Present but empty-handed: fall through and ask, then fill THIS object
		// in rather than creating a second one.
	case apierrors.IsNotFound(err):
		// Nothing there: fall through and ask, then create.
	default:
		return nil, nil, fmt.Errorf("get secret %s/%s: %w", cloud.WebdServiceNamespace, NgrokAuthTokenSecret, err)
	}
	secretExists := err == nil

	// The environment answers before the operator does: a scripted run has
	// nobody at a terminal, and one that exports the variable has said what it
	// wants without being asked.
	token := os.Getenv(ngrokAuthTokenEnv)
	source := ngrokAuthTokenEnv
	if token == "" && ask != nil {
		typed, askErr := ask(ctx)
		if askErr != nil {
			// Never read as "declined". An interrupted question and an
			// operator choosing to stay private are different answers, and
			// only one of them should leave this run quiet about it.
			return nil, nil, fmt.Errorf("ask for the %s: %w", ngrokAuthTokenEnv, askErr)
		}
		token, source = strings.TrimSpace(typed), "the answer you gave"
	}
	if token == "" {
		cliout.Info(out, "  no tunnel credential yet; the tunnel stays Pending until Secret %s/%s has a %q key "+
			"(set %s, or re-run this and answer the question)",
			cloud.WebdServiceNamespace, NgrokAuthTokenSecret, NgrokAuthTokenKey, ngrokAuthTokenEnv)
		return nil, nil, nil
	}

	// Data, not StringData, in both branches: StringData is a write-only
	// convenience the apiserver folds into Data, so a client that reads the
	// object back — the operator's broker, a test's fake client — sees nothing
	// there.
	if secretExists {
		// Fill in the object that is already there. Only the token key is
		// touched; whatever else the Secret carries is left alone, since
		// something put it there on purpose.
		if existing.Data == nil {
			existing.Data = map[string][]byte{}
		}
		_, keyWasPresent := existing.Data[NgrokAuthTokenKey]
		existing.Data[NgrokAuthTokenKey] = []byte(token)
		if err := c.Update(ctx, &existing); err != nil {
			return nil, nil, fmt.Errorf("update secret %s/%s: %w", cloud.WebdServiceNamespace, NgrokAuthTokenSecret, err)
		}
		// The value is a credential: say that it landed, never what it is.
		cliout.Info(out, "  filled in the %q of Secret %s/%s from %s",
			NgrokAuthTokenKey, cloud.WebdServiceNamespace, NgrokAuthTokenSecret, source)
		return &existing, &writtenCredential{
			filled: true, keyWasPresent: keyWasPresent, valueDigest: sha256.Sum256([]byte(token)),
		}, nil
	}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      NgrokAuthTokenSecret,
			Namespace: cloud.WebdServiceNamespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{NgrokAuthTokenKey: []byte(token)},
	}
	if err := c.Create(ctx, sec); err != nil {
		return nil, nil, fmt.Errorf("create secret %s/%s: %w", cloud.WebdServiceNamespace, NgrokAuthTokenSecret, err)
	}
	cliout.Info(out, "  created Secret %s/%s from %s", cloud.WebdServiceNamespace, NgrokAuthTokenSecret, source)
	return sec, &writtenCredential{valueDigest: sha256.Sum256([]byte(token))}, nil
}
