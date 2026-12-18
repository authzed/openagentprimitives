// pkg/controllers/agentsession/browserpod.go
//
// Per-session browser pod: two containers (chrome, gate) from the first-party
// browser image (images/browser/Dockerfile), the policy ConfigMap the gate
// reloads, the per-session gate-token Secret it is injected from, and the
// NetworkPolicy that isolates the pod (netpol.go). Pure builders only --
// Task 8b wires the reconcile loop (create, readiness, status, reap/wake)
// around these.
package agentsession

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/authz/adoptguard"
	"github.com/authzed/openagentprimitives/pkg/platform/cloud"
	credkindregistry "github.com/authzed/openagentprimitives/pkg/platform/identity/credkind/registry"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/directcred"
	"github.com/authzed/openagentprimitives/pkg/platform/podspec"
	"github.com/authzed/openagentprimitives/pkg/tools/browsergate"
	"github.com/authzed/openagentprimitives/pkg/tools/browserpolicy"
)

const browserGatePort int32 = browsergate.DefaultGatePort // 9223
const browserDebugPort = "9222"
const browserProxyAddr = "127.0.0.1:3128"

// Pinned stable real-Chrome UA (spec §2.1); bump deliberately, never per-build:
const browserUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

const (
	// labelBrowserToolbox identifies the separate browser pod's toolbox ref --
	// the sibling of labelSidecarToolbox (sidecarpod.go) for this toolbox's
	// own per-session pod.
	labelBrowserToolbox = "agentprimitives.authzed.com/browsertoolbox"

	// browserImageUID is the ONE account images/browser/Dockerfile declares
	// (useradd --uid 65532 chrome). See BuildBrowserPod's chrome-container
	// comment for why this must be pinned per-container rather than inherited
	// from podspec.HardenedPodSecurityContext's RunAsUser:1000.
	browserImageUID = 65532

	// browserTokenSecretKey is the Secret data key the per-session gate token
	// is written under (Task 8b's mintBrowserToken) and the key the gate
	// container's APBROWSERGATE_TOKEN env reads back via secretKeyRef.
	browserTokenSecretKey = "token"
	// browserPolicyConfigMapKey is the ConfigMap data key the JSON PolicyDoc
	// is written under (Task 8b's ensureBrowserPolicyConfigMap), and the file
	// name it appears as under the gate's policy mount -- so
	// APBROWSERGATE_POLICY_PATH resolves to exactly this file.
	browserPolicyConfigMapKey = "policy.json"
	// browserPolicyMountPath is where the policy ConfigMap is mounted,
	// read-only, in the gate container only.
	browserPolicyMountPath = "/etc/browserpolicy"
	// browserProfileMountPath is Chrome's --user-data-dir: an emptyDir, so a
	// fresh (ephemeral) profile every pod boot -- matches
	// BrowserToolboxSpec.State's only Phase A value.
	browserProfileMountPath = "/home/chrome/profile"

	browserProfileVolume = "profile"
	browserTmpVolume     = "tmp"
	browserPolicyVolume  = "policy"
)

// BrowserPodName returns the deterministic name for a session's per-session
// browser pod for the given toolbox ref: "<session>-browser-<ref>". Mirrors
// SidecarPodName's plain concatenation: the pod NAME is left whole (a pod may
// be named with up to 253 bytes) and BuildBrowserPod gives a long-named pod a
// hostname that fits a DNS label through podspec.ApplyHostname.
//
// The concatenation is ambiguous across sessions ("a" + ref "b-browser-c" and
// "a-browser-b" + ref "c" collide), so every object under these names is
// checked for this session's controller reference before it is adopted; see
// checkBrowserObjectOwner.
func BrowserPodName(sess *spiceboxv1alpha1.AgentSession, ref string) string {
	return sess.Name + "-browser-" + ref
}

// BrowserTokenSecretName returns the per-session gate-token Secret's name:
// "<session>-browser-<ref>-token".
func BrowserTokenSecretName(sess *spiceboxv1alpha1.AgentSession, ref string) string {
	return BrowserPodName(sess, ref) + "-token"
}

// BrowserStateSecretName returns the per-session browser STATE Secret's name:
// "<session>-browser-<ref>-state". This Secret exists ONLY for a `persistent`
// toolbox (C9); the operator creates it empty and the runner is its sole
// content writer (captured cookies + localStorage). Like the gate-token Secret
// it is deliberately KEPT across reap so a wake re-injects from it.
func BrowserStateSecretName(sess *spiceboxv1alpha1.AgentSession, ref string) string {
	return BrowserPodName(sess, ref) + "-state"
}

// BrowserPolicyConfigMapName returns the per-session browser policy
// ConfigMap's name: "<session>-browser-<ref>-policy".
func BrowserPolicyConfigMapName(sess *spiceboxv1alpha1.AgentSession, ref string) string {
	return BrowserPodName(sess, ref) + "-policy"
}

// BrowserNetworkPolicyName returns the per-session browser NetworkPolicy's
// name: "<session>-browser-<ref>-netpol" -- mirrors SidecarNetworkPolicyName
// (netpol.go:328).
func BrowserNetworkPolicyName(sess *spiceboxv1alpha1.AgentSession, ref string) string {
	return BrowserPodName(sess, ref) + "-netpol"
}

// DeriveBrowserEffectiveSites maps spec.Access.Sites into the resolved
// EffectiveSites list with Source "explicit", then appends identityHosts with
// Source "identity" -- the hosts a bound identity's directCredentials catalog
// contributes, which the caller passes ONLY when spec.access.identitySites is
// set (nil otherwise: the catalog is still listed onto status, but its hosts
// do not widen the allowlist). Explicit entries always precede identity ones.
//
// Host canonicalization is NOT optional: browserpolicy.Match (and Decide)
// assume every Site.Host they compare against is ALREADY canonical (lowercased,
// no trailing dot), and this is the one place that guarantee is established
// before the value reaches the gate's PolicyDoc (BuildBrowserPolicyDoc) or any
// runner-side pre-check. Identity hosts arrive canonical from the directcred
// source, but are re-canonicalized here so the one guarantee has one owner.
//
// Pure and deterministic: same inputs in, same slice out, on every call -- no
// clock, no randomness, no I/O. That purity is what makes the status write
// (ResolvedBrowserToolbox.EffectiveSites) idempotent across re-reconciles.
//
// A Host that fails CanonicalHost is DROPPED rather than carried through
// un-normalized or erroring the whole derivation. The CRD's Pattern marker on
// BrowserSite.Host (browsertoolbox_types.go) already forbids anything
// CanonicalHost would reject, so this path is believed unreachable in
// practice -- but failing closed costs nothing here: in allowlist mode a
// dropped entry only NARROWS the effective allowlist (strictly safer than
// including a malformed entry verbatim); in blocklist mode dropping an entry
// would instead WIDEN reachability for that one host, which is exactly why
// the CRD pattern exists to keep this branch unreachable in the first place,
// rather than relying on this fail-closed default alone.
func DeriveBrowserEffectiveSites(spec spiceboxv1alpha1.BrowserToolboxSpec, identityHosts []directcred.Host) []spiceboxv1alpha1.BrowserEffectiveSite {
	sites := make([]spiceboxv1alpha1.BrowserEffectiveSite, 0, len(spec.Access.Sites)+len(identityHosts))
	explicit := make(map[string]bool, len(spec.Access.Sites))
	for _, s := range spec.Access.Sites {
		host, err := browserpolicy.CanonicalHost(s.Host)
		if err != nil {
			continue
		}
		explicit[host] = true
		sites = append(sites, spiceboxv1alpha1.BrowserEffectiveSite{
			Host:   host,
			Exact:  s.Exact,
			Source: "explicit",
		})
	}
	for _, h := range identityHosts {
		host, err := browserpolicy.CanonicalHost(h.Name)
		if err != nil {
			continue
		}
		// An explicit site is authoritative for its host: browserpolicy.Decide
		// ORs across every entry with no precedence, so a looser identity-derived
		// entry for the SAME host (e.g. a 1Password "AnywhereOnWebsite" record,
		// Exact:false) would silently WIDEN an operator's explicit Exact:true to
		// cover subdomains. Skip the identity entry when the host is already
		// listed explicitly; identity entries only ADD hosts the operator did not
		// name, never relax a host the operator did.
		if explicit[host] {
			continue
		}
		sites = append(sites, spiceboxv1alpha1.BrowserEffectiveSite{
			Host:   host,
			Exact:  h.Exact,
			Source: "identity",
		})
	}
	return sites
}

// errBrowserCatalogTerminal marks a resolveBrowserCatalog error as a
// permanent misconfiguration -- the operator must edit the CR; retrying the
// reconcile changes nothing. The caller (controller.go's browser block) does
// errors.Is(err, errBrowserCatalogTerminal) and calls markBootFailed ONLY for
// these; every other error here -- a non-NotFound Get blip on the identity or
// its backing Secret, or a List call that hit a rate limit -- is returned
// UNWRAPPED so the caller instead returns the error and the normal
// controller-runtime requeue-with-backoff retries the reconcile. This mirrors
// pkg/controllers/agentidentity/controller.go's reconcileStatus: known
// permanent-misconfiguration sentinels (ErrSecretKeyMissing, ErrExpired, …)
// route to setInvalid, while its `default:` branch on an unclassified
// checkCredentialSecret error is commented "transient (API error) — requeue".
var errBrowserCatalogTerminal = stderrors.New("browser catalog: permanent misconfiguration")

// errBrowserIdentityUnverified marks a catalog that must not be listed yet:
// the bound identity's own reconciler has not (re)verified the credential the
// session is about to list with. Transient -- the identity reconciler settling
// fixes it -- so it is returned unwrapped by errBrowserCatalogTerminal and the
// reconcile requeues with backoff.
var errBrowserIdentityUnverified = stderrors.New("bound AgentIdentity has not verified this credential")

const (
	// MaxBrowserCatalogLogins caps how many logins one toolbox's catalog may
	// carry onto AgentSession status. Must equal the MaxItems marker on
	// ResolvedBrowserToolbox.Catalog. Past it the session fails visibly
	// rather than retrying a status write the apiserver will keep refusing.
	// With MaxBrowserLoginHosts it bounds the catalog, its identity-derived
	// effectiveSites, and the gate policy ConfigMap well under the object
	// size limits.
	MaxBrowserCatalogLogins = 500
	// MaxBrowserLoginHosts caps the hosts one login may carry. Must equal the
	// MaxItems marker on BrowserLoginRef.Hosts.
	MaxBrowserLoginHosts = 16

	// browserCatalogListTimeout bounds one directcred Source.List call. The
	// backend's SDK sets no deadline of its own and the call runs on the
	// session reconciler's worker; a timeout is transient like any List error.
	browserCatalogListTimeout = 30 * time.Second
)

// checkBrowserCatalogSize refuses a listing larger than the status fields can
// hold, naming the count and the cap.
func checkBrowserCatalogSize(refs []directcred.Ref) error {
	if len(refs) > MaxBrowserCatalogLogins {
		return fmt.Errorf("the identity lists %d logins, more than the %d a session catalog can hold; narrow the vault or login Secret: %w",
			len(refs), MaxBrowserCatalogLogins, errBrowserCatalogTerminal)
	}
	for _, ref := range refs {
		if len(ref.Hosts) > MaxBrowserLoginHosts {
			return fmt.Errorf("login %q has %d websites, more than the %d a catalog entry can hold: %w",
				ref.ID, len(ref.Hosts), MaxBrowserLoginHosts, errBrowserCatalogTerminal)
		}
	}
	return nil
}

// checkIdentityVerified reports whether id's own reconciler has verified the
// credential credName as it stands now, which is the precondition for listing
// with it. Its Valid condition must be True for the current generation (so a
// spec edit -- a new credential, a changed vault -- has been seen), and any
// vault it pinned for credName must have been pinned against the token the
// session just read (so a rotated token has been re-verified). For a source
// that pins a vault, a verified identity always carries the pin; one that does
// not (the secret source) has nothing further to match. Without this a session
// could list before verification ran and, with no pin to pass, resolve the
// vault by name, skipping the exactly-one-vault check.
func checkIdentityVerified(id *spiceboxv1alpha1.AgentIdentity, credName, tokenFingerprint string) error {
	cond := meta.FindStatusCondition(id.Status.Conditions, spiceboxv1alpha1.AgentIdentityConditionValid)
	switch {
	case cond == nil:
		return fmt.Errorf("AgentIdentity %q has no Valid condition yet: %w", id.Name, errBrowserIdentityUnverified)
	case cond.Status != metav1.ConditionTrue:
		return fmt.Errorf("AgentIdentity %q is not Valid (%s): %w", id.Name, cond.Reason, errBrowserIdentityUnverified)
	case id.Status.ObservedGeneration != id.Generation:
		return fmt.Errorf("AgentIdentity %q status is for generation %d, spec is at %d: %w",
			id.Name, id.Status.ObservedGeneration, id.Generation, errBrowserIdentityUnverified)
	}
	for _, pv := range id.Status.PinnedVaults {
		if pv.Credential == credName && pv.TokenFingerprint != tokenFingerprint {
			return fmt.Errorf("AgentIdentity %q credential %q was verified against a different token: %w",
				id.Name, credName, errBrowserIdentityUnverified)
		}
	}
	return nil
}

// resolveBrowserCatalog resolves the bound identity's login catalog and the
// identity-derived hosts for one BrowserToolbox ref, honoring the
// once-per-start, again-on-wake listing cadence (spec §1.5). It returns empty
// results (no error) for a toolbox that binds no identity.
//
// Listing cadence: the directcred Source.List is called ONLY when there is no
// prior status entry for this ref, when the session is waking this reconcile,
// when the toolbox now binds a different identity than the prior list, or when
// the credential's fingerprint has changed since the prior list. The
// fingerprint is the digest of the source's token where it has one (the
// onepassword token, which also keys the identity's vault pin), so a backend
// whose items change under an unchanged token re-lists on the next wake. For a
// source whose Secret IS the catalog (the secret source: no single token key)
// it is the digest of that Secret's resourceVersion, so editing the login
// Secret re-lists on the next reconcile.
// A List runs only once the identity's own reconciler has verified the
// credential as it stands (checkIdentityVerified); until then the reconcile
// requeues. Otherwise the prior entry's catalog and identity-derived hosts
// are carried forward verbatim, so a steady-state reconcile makes no List call
// and rewrites nothing. Values never leave the Source: List returns only
// {id, label, hosts}.
//
// Fails CLOSED on permanent misconfiguration (a missing AgentIdentity, a
// directCredentials credential or backing Secret that does not exist, an
// unregistered credential type or directcred source kind) -- those are
// wrapped with errBrowserCatalogTerminal and the caller ends the session
// rather than running the browser with a silently-empty catalog. A TRANSIENT
// failure -- a non-NotFound Get error on the identity or the Secret, or a
// source List error (a 1Password rate-limit/network blip, say) -- is
// returned unwrapped instead, so the caller requeues: a credentialed browser
// session must not die permanently over a blip at session start or wake.
//
// A RUNNING session is not ended by its identity going away. When the
// session's runner has started, this is not a wake, and the prior catalog was
// listed from the same identity, then an identity or backing Secret that is
// missing, or an identity that has not (re)verified the credential as it now
// stands -- the window in which either is being deleted and recreated -- keeps
// the prior catalog and its hosts (holdPriorCatalog): the browser keeps what it
// was already granted, and nothing new is listed, so no new host is granted,
// until the identity verifies again. At start and at wake the same conditions
// still fail (missing) or requeue (unverified) as above.
func (r *Reconciler) resolveBrowserCatalog(
	ctx context.Context,
	sess *spiceboxv1alpha1.AgentSession,
	ref string,
	tbSpec spiceboxv1alpha1.BrowserToolboxSpec,
	waking bool,
) (catalog []spiceboxv1alpha1.BrowserLoginRef, fingerprint, identityName string, identityHosts []directcred.Host, err error) {
	identityName = tbSpec.Access.Identity
	if identityName == "" {
		// No identity bound: no catalog, no identity-derived sites (Phase A shape).
		return nil, "", "", nil, nil
	}

	prior := findResolvedBrowser(sess.Status.ResolvedBrowserToolboxes, ref)
	// holdable: a running session whose prior catalog came from this same
	// identity keeps it through the identity's own deletion/recreation window.
	holdable := prior != nil && !waking && podAlreadyStarted(sess) && prior.IdentityName == identityName

	var id spiceboxv1alpha1.AgentIdentity
	if gErr := r.Client.Get(ctx, types.NamespacedName{Namespace: sess.Namespace, Name: identityName}, &id); gErr != nil {
		if errors.IsNotFound(gErr) {
			if holdable {
				return r.holdPriorCatalog(ctx, sess, prior, fmt.Sprintf("AgentIdentity %q not found", identityName))
			}
			// Permanent: the toolbox's identity ref names nothing; the operator
			// must fix the ref or recreate the identity.
			return nil, "", identityName, nil, fmt.Errorf("get AgentIdentity %q: %w: %v", identityName, errBrowserCatalogTerminal, gErr)
		}
		// Transient: an apiserver Get blip. Returned unwrapped so the caller
		// requeues instead of ending the session.
		return nil, "", identityName, nil, fmt.Errorf("get AgentIdentity %q: %w", identityName, gErr)
	}

	// The FIRST credential carrying a directCredentials block, by declaration
	// order. Multiple directCredentials credentials on one identity is legal;
	// the browser binds the first deterministically. Block presence -- not a
	// `c.Type == "directCredentials"` literal -- is the credkind's own HasBlock
	// test, the same read the browsertoolbox reconciler's hasDirectCredentials
	// and the agentidentity reconciler's verifyDirectCredential use.
	var cred *spiceboxv1alpha1.AgentCredential
	for i := range id.Spec.Credentials {
		if id.Spec.Credentials[i].DirectCredentials != nil {
			cred = &id.Spec.Credentials[i]
			break
		}
	}
	if cred == nil {
		// Permanent: a structural problem with the identity's spec -- no amount
		// of retrying adds a directCredentials credential to it.
		return nil, "", identityName, nil, fmt.Errorf("AgentIdentity %q has no directCredentials credential: %w", identityName, errBrowserCatalogTerminal)
	}

	// Classify through the credkind registry (never a cred.Type switch) to
	// locate the backing Secret and the key -- if any -- holding the source's
	// token. The vault-less secret backend has no single token key (key ""),
	// so its fingerprint is over no bytes and is constant.
	k, kErr := credkindregistry.Get(cred.Type)
	if kErr != nil {
		// Permanent: an unregistered/unknown credential type is a structural/config
		// error on the credential, not something a requeue resolves.
		return nil, "", identityName, nil, fmt.Errorf("classify credential %q: %w: %v", cred.Name, errBrowserCatalogTerminal, kErr)
	}
	secRef := k.SecretRef(*cred)
	if secRef == nil || secRef.Name == "" {
		// Permanent: the credential's own shape has no Secret to read.
		return nil, "", identityName, nil, fmt.Errorf("credential %q has no backing Secret: %w", cred.Name, errBrowserCatalogTerminal)
	}

	secretData, secretRV, rErr := r.readDirectCredSecret(ctx, sess, id.Namespace, secRef.Name)
	if rErr != nil {
		if errors.IsNotFound(rErr) {
			if holdable {
				return r.holdPriorCatalog(ctx, sess, prior, fmt.Sprintf("credential Secret %q not found", secRef.Name))
			}
			// Permanent: the credential's secretRef names a Secret that does not
			// exist -- a config problem on the CR, not a timing blip.
			return nil, "", identityName, nil, fmt.Errorf("read credential Secret %q: %w: %v", secRef.Name, errBrowserCatalogTerminal, rErr)
		}
		// Transient: an apiserver Get/adopt blip reading an otherwise-present
		// Secret. Returned unwrapped so the caller requeues.
		return nil, "", identityName, nil, fmt.Errorf("read credential Secret %q: %w", secRef.Name, rErr)
	}

	src, ok := directcred.Get(cred.DirectCredentials.Source)
	if !ok {
		// Permanent: the registry miss the spec calls out explicitly -- the
		// binary is missing the source's blank import, or the CR names a kind
		// that was never registered. Retrying never fixes either.
		return nil, "", identityName, nil, fmt.Errorf(
			"no directcred source registered for source kind %q (the binary may be missing its blank import under pkg/platform/identity/directcred/): %w",
			cred.DirectCredentials.Source, errBrowserCatalogTerminal)
	}

	cfg := directcred.Config{
		SecretData: secretData,
		Vault:      cred.DirectCredentials.Vault,
		VaultID:    pinnedVaultID(&id, cred.Name),
	}

	fingerprint = browserCatalogFingerprint(secRef.Key, secretData, secretRV)

	if prior != nil && !waking && prior.IdentityName == identityName && prior.CatalogFingerprint == fingerprint {
		// Carry forward: no List call, no status churn. Identity hosts come from
		// the carried catalog so the derive stays a pure function of it. The
		// identity must match too: the secret source's fingerprint is constant
		// across identities, so a toolbox re-pointed at another identity would
		// otherwise keep the old identity's logins and allowed hosts.
		return prior.Catalog, prior.CatalogFingerprint, identityName, browserLoginHosts(prior.Catalog), nil
	}

	if vErr := checkIdentityVerified(&id, cred.Name, fingerprint); vErr != nil {
		if holdable {
			return r.holdPriorCatalog(ctx, sess, prior, vErr.Error())
		}
		// Transient: returned unwrapped so the caller requeues until the
		// identity's reconciler has verified what is about to be listed.
		return nil, "", identityName, nil, vErr
	}

	lctx, cancel := context.WithTimeout(ctx, browserCatalogListTimeout)
	defer cancel()
	refs, lErr := src.List(lctx, cfg)
	if lErr != nil {
		// Transient: a rate-limit/network blip or timeout against the
		// directcred backend (e.g. 1Password). Returned unwrapped so the caller
		// requeues.
		return nil, "", identityName, nil, fmt.Errorf("list logins: %w", lErr)
	}
	if sErr := checkBrowserCatalogSize(refs); sErr != nil {
		return nil, "", identityName, nil, sErr
	}
	catalog = browserLoginRefs(refs)
	return catalog, fingerprint, identityName, browserLoginHosts(catalog), nil
}

// browserCatalogFingerprint is the catalog's re-list key. Where the
// credential names a token key, it is the digest of that token: the identity's
// vault pin is recorded against the same digest (checkIdentityVerified), and a
// vault backend's catalog changes only with the token or on a wake. Where it
// names none, the Secret itself is the catalog, so the key is the digest of
// the Secret's resourceVersion and any edit to it re-lists. A resourceVersion
// rather than the data: hashing the values would put a digest of every stored
// password onto session status.
func browserCatalogFingerprint(tokenKey string, data map[string][]byte, resourceVersion string) string {
	if tokenKey != "" {
		return SecretTokenHash(data[tokenKey])
	}
	return SecretTokenHash([]byte("resourceVersion:" + resourceVersion))
}

// holdPriorCatalog returns a running session's prior catalog unchanged while
// its identity cannot be verified (see resolveBrowserCatalog): the browser
// keeps the hosts it was already granted and gains none. Logged every pass so
// the hold is visible for as long as it lasts.
func (r *Reconciler) holdPriorCatalog(
	ctx context.Context,
	sess *spiceboxv1alpha1.AgentSession,
	prior *spiceboxv1alpha1.ResolvedBrowserToolbox,
	why string,
) ([]spiceboxv1alpha1.BrowserLoginRef, string, string, []directcred.Host, error) {
	log.FromContext(ctx).Info("browser identity unavailable mid-session; keeping the prior login catalog and granting no new hosts until it verifies again",
		"session", sess.Namespace+"/"+sess.Name, "browser", prior.Ref, "identity", prior.IdentityName, "reason", why)
	return prior.Catalog, prior.CatalogFingerprint, prior.IdentityName, browserLoginHosts(prior.Catalog), nil
}

// readDirectCredSecret reads a directCredentials backing Secret's data
// verbatim, with its resourceVersion. When the SecretReader guard is wired it adopts the Secret first,
// and only when it is not adopted already (adoptCredentialSecret: this runs on
// every reconcile, and the identity's own controller normally adopted it), then
// reads through the guard's LIVE reader -- a just-adopted label is not yet in
// the filtered cache -- mirroring materializeSidecarSecret. A missing Secret surfaces as the read error, which
// the caller fails closed on.
func (r *Reconciler) readDirectCredSecret(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, ns, name string) (map[string][]byte, string, error) {
	var reader client.Reader = r.Client
	if r.SecretReader != nil {
		credRef := types.NamespacedName{Namespace: ns, Name: name}
		ownerRef := types.NamespacedName{Namespace: sess.Namespace, Name: sess.Name}
		if aErr := r.adoptCredentialSecret(ctx, credRef, ownerRef); aErr != nil && !errors.IsNotFound(aErr) {
			return nil, "", fmt.Errorf("adopt: %w", aErr)
		}
		reader = r.SecretReader.Reader
	}
	var sec corev1.Secret
	if gErr := reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &sec); gErr != nil {
		return nil, "", gErr
	}
	return sec.Data, sec.ResourceVersion, nil
}

// findResolvedBrowser returns the prior resolved entry for ref, or nil. Used by
// the catalog carry-forward to copy an unchanged catalog rather than re-listing.
func findResolvedBrowser(list []spiceboxv1alpha1.ResolvedBrowserToolbox, ref string) *spiceboxv1alpha1.ResolvedBrowserToolbox {
	for i := range list {
		if list[i].Ref == ref {
			return &list[i]
		}
	}
	return nil
}

// pinnedVaultID returns the vault id the identity's status pinned for credName,
// or "" when none is recorded (a source with no vault concept, or not yet
// verified). Fed to directcred.Config.VaultID so the list runs against the
// proven vault.
func pinnedVaultID(id *spiceboxv1alpha1.AgentIdentity, credName string) string {
	for _, pv := range id.Status.PinnedVaults {
		if pv.Credential == credName {
			return pv.VaultID
		}
	}
	return ""
}

// browserLoginRefs projects the directcred source's refs onto the status type,
// sorted by ID so the stamped catalog is deterministic and the status write
// stays idempotent. Carries only {id, label, hosts} -- never a value.
func browserLoginRefs(refs []directcred.Ref) []spiceboxv1alpha1.BrowserLoginRef {
	out := make([]spiceboxv1alpha1.BrowserLoginRef, 0, len(refs))
	for _, ref := range refs {
		hosts := make([]spiceboxv1alpha1.BrowserLoginHost, 0, len(ref.Hosts))
		for _, h := range ref.Hosts {
			hosts = append(hosts, spiceboxv1alpha1.BrowserLoginHost{Host: h.Name, Exact: h.Exact})
		}
		out = append(out, spiceboxv1alpha1.BrowserLoginRef{ID: ref.ID, Label: ref.Label, Hosts: hosts})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// browserLoginHosts flattens a catalog's per-ref hosts into the directcred.Host
// slice DeriveBrowserEffectiveSites merges. Used both for a freshly-listed
// catalog and a carried-forward one, so the identity-derived sites are a pure
// function of whichever catalog is in hand.
func browserLoginHosts(catalog []spiceboxv1alpha1.BrowserLoginRef) []directcred.Host {
	var hosts []directcred.Host
	for _, ref := range catalog {
		for _, h := range ref.Hosts {
			hosts = append(hosts, directcred.Host{Name: h.Host, Exact: h.Exact})
		}
	}
	return hosts
}

// BuildBrowserPolicyDoc converts a ResolvedBrowserToolbox's effective sites
// (plus its Access mode) into the browserpolicy.PolicyDoc JSON document the
// gate reloads from the per-session ConfigMap.
func BuildBrowserPolicyDoc(rt spiceboxv1alpha1.ResolvedBrowserToolbox) browserpolicy.PolicyDoc {
	sites := make([]browserpolicy.Site, 0, len(rt.EffectiveSites))
	for _, s := range rt.EffectiveSites {
		sites = append(sites, browserpolicy.Site{Host: s.Host, Exact: s.Exact})
	}
	return browserpolicy.PolicyDoc{Mode: rt.Spec.Access.Mode, Sites: sites}
}

// BuildBrowserPod builds the per-session browser pod: two containers from
// imageRef (images/browser/Dockerfile) sharing one pod network namespace --
// "chrome" (headless Chromium, egress forced through the gate's loopback
// forward proxy) and "gate" (browsergate.Gate: the policy-enforcing proxy
// Chrome's --proxy-server points at, plus the authenticated DevTools
// reverse-proxy the runner calls).
//
// sandbox decides whether chrome's command appends --no-sandbox (Sandboxed
// false -- every Phase A cloud.Strategy, see cloud.BrowserChromeSandbox's own
// doc comment) or instead relies on Chrome's native seccomp/userns sandbox
// (Sandboxed true; not yet reachable in Phase A).
//
// Security posture: the pod-level context is
// podspec.HardenedPodSecurityContext() UNMODIFIED (RunAsNonRoot, UID/GID/
// FSGroup 1000, seccomp RuntimeDefault). The GATE container inherits it
// unmodified -- fully hardened, no per-container relaxation, exactly like
// every other hardened container in this package. The CHROME container
// overrides RunAsUser/RunAsGroup to 65532: images/browser/Dockerfile's only
// account (useradd --uid 65532 chrome) owns /home/chrome, mode 0700 -- a
// container running as the pod-level default UID 1000 could not even
// traverse into that directory to reach the --user-data-dir mount point
// below it. ReadOnlyRootFilesystem, AllowPrivilegeEscalation=false and
// Capabilities Drop:[ALL] are NOT relaxed for chrome; two emptyDir volumes
// supply the writable paths it actually needs instead:
//
//   - "profile" at browserProfileMountPath (--user-data-dir): ephemeral by
//     construction -- a fresh profile every pod boot, matching
//     BrowserToolboxSpec.State's only Phase A value.
//   - "tmp" at /tmp: chromium's --disable-dev-shm-usage avoids the default
//     64MB /dev/shm tmpfs by writing shared-memory-backed temp files under
//     the OS temp dir instead, which defaults to /tmp -- the same
//     ReadOnlyRootFilesystem-needs-a-writable-/tmp pattern
//     cosidecar.BuildContainer and the runner/sandbox pods
//     (pkg/controllers/agentsession/podspec.go, pkg/platform/podspec) already
//     use, rather than redirecting TMPDIR or relaxing the flag.
//
// Both emptyDirs are writable by chrome's overridden UID via the pod-level
// FSGroup:1000 supplementary group kubelet adds to EVERY container
// regardless of that container's own RunAsUser/RunAsGroup -- so FSGroup
// itself needs no override.
func BuildBrowserPod(sess *spiceboxv1alpha1.AgentSession, rt spiceboxv1alpha1.ResolvedBrowserToolbox, imageRef string, sandbox cloud.BrowserChromeSandbox) (*corev1.Pod, error) {
	if imageRef == "" {
		return nil, fmt.Errorf("build browser pod %q: empty image ref", rt.Ref)
	}

	chromeSecCtx := podspec.HardenedContainerSecurityContext()
	chromeSecCtx.RunAsUser = ptr.To(int64(browserImageUID))
	chromeSecCtx.RunAsGroup = ptr.To(int64(browserImageUID))

	chromeCmd := []string{
		"chromium",
		"--headless=new",
		"--remote-debugging-port=" + browserDebugPort,
		"--remote-debugging-address=127.0.0.1",
		"--proxy-server=" + browserProxyAddr,
		"--proxy-bypass-list=<-loopback>",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-sync",
		"--disable-extensions",
		"--disable-background-networking",
		"--disable-dev-shm-usage",
		// Crashpad needs a writable database directory before it parses any
		// disable flag: without these three, the handler exits with
		// "--database is required" and chromium dies with SIGTRAP (exit 133)
		// under ReadOnlyRootFilesystem, because the image's /home/chrome is
		// read-only at runtime (found on a real kubelet; no suite runs the
		// real image under the real securityContext).
		"--disable-crash-reporter",
		"--disable-breakpad",
		"--crash-dumps-dir=/tmp",
		"--user-data-dir=" + browserProfileMountPath,
		"--user-agent=" + browserUserAgent,
		"about:blank",
	}
	if !sandbox.Sandboxed {
		chromeCmd = append(chromeCmd, "--no-sandbox")
	}

	chrome := corev1.Container{
		Name:            "chrome",
		Image:           imageRef,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         chromeCmd,
		// HOME points at the profile emptyDir: the image's passwd entry says
		// /home/chrome, which is read-only at runtime, and chromium writes
		// $HOME/.config and $HOME/.pki on boot.
		Env:             []corev1.EnvVar{{Name: "HOME", Value: browserProfileMountPath}},
		SecurityContext: chromeSecCtx,
		VolumeMounts: []corev1.VolumeMount{
			{Name: browserProfileVolume, MountPath: browserProfileMountPath},
			{Name: browserTmpVolume, MountPath: "/tmp"},
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}

	gate := corev1.Container{
		Name:            "gate",
		Image:           imageRef,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"apbrowsergate"},
		Env: []corev1.EnvVar{
			{
				Name: "APBROWSERGATE_TOKEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: BrowserTokenSecretName(sess, rt.Ref)},
						Key:                  browserTokenSecretKey,
					},
				},
			},
			{Name: "APBROWSERGATE_POLICY_PATH", Value: browserPolicyMountPath + "/" + browserPolicyConfigMapKey},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: browserPolicyVolume, MountPath: browserPolicyMountPath, ReadOnly: true},
		},
		SecurityContext: podspec.HardenedContainerSecurityContext(),
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/healthz",
					Port: intstr.FromInt32(browserGatePort),
				},
			},
			PeriodSeconds:    1,
			FailureThreshold: 30, // mirrors cosidecar.buildStartupProbe's default give-up window
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      BrowserPodName(sess, rt.Ref),
			Namespace: sess.Namespace,
			Labels: map[string]string{
				"agentprimitives.authzed.com/agentsession": sess.Name,
				labelBrowserToolbox:                        rt.Ref,
			},
			OwnerReferences: sessionOwnerRef(sess),
		},
		Spec: corev1.PodSpec{
			// A long-running per-session server: restart on crash, mirroring
			// BuildSidecarPod's separate-pod rationale.
			RestartPolicy: corev1.RestartPolicyOnFailure,
			// The browser pod has no business holding an apiserver credential.
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext:              podspec.HardenedPodSecurityContext(),
			Containers:                   []corev1.Container{chrome, gate},
			Volumes: []corev1.Volume{
				{
					Name:         browserProfileVolume,
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				},
				{
					Name:         browserTmpVolume,
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				},
				{
					Name: browserPolicyVolume,
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: BrowserPolicyConfigMapName(sess, rt.Ref)},
							Items: []corev1.KeyToPath{{
								Key:  browserPolicyConfigMapKey,
								Path: browserPolicyConfigMapKey,
							}},
						},
					},
				},
			},
		},
	}
	// "<session>-browser-<ref>" passes the 63-byte hostname limit with quite
	// ordinary session and toolbox names, exactly like a separate-pod sidecar.
	podspec.ApplyHostname(pod)
	return pod, nil
}

// errBrowserObjectOwnedElsewhere marks a per-session browser object (gate token
// Secret, policy ConfigMap, NetworkPolicy, pod) that already exists under this
// session's deterministic name but belongs to a different, live session. The
// names are plain concatenations ("<session>-browser-<ref>"), so two sessions
// in one namespace can be crafted to collide; adopting the other session's
// object would hand this session's runner its token and its Chrome. It is
// terminal: the collision does not go away by retrying.
var errBrowserObjectOwnedElsewhere = stderrors.New("belongs to another session")

// errBrowserObjectAwaitingGC marks a per-session browser object still owned by
// a deleted session of the same name (a session recreated before garbage
// collection reaped the old one's dependents). It clears on its own, so the
// reconcile retries instead of failing the session.
var errBrowserObjectAwaitingGC = stderrors.New("awaiting garbage collection")

// checkBrowserObjectOwner refuses to adopt obj unless sess is its controller.
// An object controlled by a deleted session of the same name is reported as
// errBrowserObjectAwaitingGC; anything else (another live session, an
// unowned or differently-owned object) as errBrowserObjectOwnedElsewhere.
func (r *Reconciler) checkBrowserObjectOwner(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, obj metav1.Object, kind string) error {
	if controllerOwnedBySession(obj, sess) {
		return nil
	}
	owner := metav1.GetControllerOf(obj)
	if owner != nil && owner.Kind == "AgentSession" {
		var prev spiceboxv1alpha1.AgentSession
		err := r.Client.Get(ctx, types.NamespacedName{Namespace: sess.Namespace, Name: owner.Name}, &prev)
		switch {
		case errors.IsNotFound(err) || (err == nil && prev.UID != owner.UID):
			return fmt.Errorf("%s %q is still owned by deleted session %q (uid %s): %w",
				kind, obj.GetName(), owner.Name, owner.UID, errBrowserObjectAwaitingGC)
		case err != nil:
			return fmt.Errorf("get owning session %q of %s %q: %w", owner.Name, kind, obj.GetName(), err)
		}
		return fmt.Errorf("%s %q %w %q, not %q", kind, obj.GetName(), errBrowserObjectOwnedElsewhere, owner.Name, sess.Name)
	}
	return fmt.Errorf("%s %q is not controlled by session %q and %w", kind, obj.GetName(), sess.Name, errBrowserObjectOwnedElsewhere)
}

// browserReconcileFailed decides what a failed browser step does to the
// session. A name collision with another live session is terminal. A
// leftover awaiting garbage collection, or any error once a runner has
// started, is returned so controller-runtime retries with backoff: an
// apiserver blip must not end a session that is already serving. Before the
// runner exists nothing else can relay the failure, so it fails the session
// with the cause, as it always has.
func (r *Reconciler) browserReconcileFailed(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, ref, step string, err error) (ctrl.Result, error) {
	msg := fmt.Sprintf("browser %q: %s: %v", ref, step, err)
	if !stderrors.Is(err, errBrowserObjectOwnedElsewhere) &&
		(stderrors.Is(err, errBrowserObjectAwaitingGC) || podAlreadyStarted(sess)) {
		log.FromContext(ctx).Info("browser reconcile step failed; retrying",
			"session", sess.Namespace+"/"+sess.Name, "browser", ref, "step", step, "err", err.Error())
		return ctrl.Result{}, fmt.Errorf("browser %q: %s: %w", ref, step, err)
	}
	return r.markBootFailed(ctx, sess, spiceboxv1alpha1.ReasonAgentSessionBrowserBootFailed, msg)
}

// browserPodState is what one reconcile pass observed about a per-session
// browser pod. Mirrors sidecarPodState, minus the token-rotation Replacing case:
// the gate token is read-before-mint (mintBrowserToken), so it never rotates and
// the pod is never torn down for a token change. PodIP is set once the pod is
// Ready; Failure is non-nil for a terminal (crashloop / unpullable) wedge or a
// pod that stayed not-Ready past sidecarReadyDeadline.
type browserPodState struct {
	PodIP   string
	Failure *spiceboxv1alpha1.SidecarPodFailure
}

// mintBrowserToken resolves the per-session gate-token Secret and stamps
// rt.TokenHash from the value actually in hand. READ-BEFORE-MINT is the whole
// point: an existing Secret is reused verbatim, so a re-reconcile — and a
// reap/wake, where the pod is deleted but the Secret survives — recomputes the
// SAME hash and never rewrites the token. Only when the Secret is absent is a
// fresh 32-byte hex token minted and created (with the adoption label so the
// operator's later guarded reads find it in the label-filtered cache). A Create
// race is resolved by re-reading the winner's value.
func (r *Reconciler) mintBrowserToken(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, rt *spiceboxv1alpha1.ResolvedBrowserToolbox) error {
	name := BrowserTokenSecretName(sess, rt.Ref)
	key := types.NamespacedName{Namespace: sess.Namespace, Name: name}
	sec, err := r.getSecret(ctx, key)
	switch {
	case err == nil:
		// Existing token — reuse it unchanged, but only if it is this session's.
		if oerr := r.checkBrowserObjectOwner(ctx, sess, sec, "browser gate-token Secret"); oerr != nil {
			return oerr
		}
	case errors.IsNotFound(err):
		tok, genErr := generateToken()
		if genErr != nil {
			return fmt.Errorf("generate browser gate token for %q: %w", rt.Ref, genErr)
		}
		sec = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: sess.Namespace,
				Labels: map[string]string{
					"agentprimitives.authzed.com/agentsession": sess.Name,
				},
				OwnerReferences: sessionOwnerRef(sess),
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{browserTokenSecretKey: []byte(tok)},
		}
		// Enter the label-filtered cache + pass the SecretReader guard on later
		// reads, exactly like the memory-token Secret.
		adoptguard.WithAdoptedLabel(sec)
		if createErr := r.Client.Create(ctx, sec); createErr != nil {
			if !errors.IsAlreadyExists(createErr) {
				return fmt.Errorf("create browser gate-token Secret %q: %w", name, createErr)
			}
			// Raced with another writer: re-read so TokenHash reflects the token
			// that actually landed, not the one this pass generated and discarded.
			reread, getErr := r.getSecret(ctx, key)
			if getErr != nil {
				return fmt.Errorf("get browser gate-token Secret %q after create race: %w", name, getErr)
			}
			if oerr := r.checkBrowserObjectOwner(ctx, sess, reread, "browser gate-token Secret"); oerr != nil {
				return oerr
			}
			sec = reread
		}
	default:
		return fmt.Errorf("get browser gate-token Secret %q: %w", name, err)
	}
	rt.TokenHash = SecretTokenHash(sec.Data[browserTokenSecretKey])
	return nil
}

// ensureBrowserStateSecret creates the per-session browser STATE Secret EMPTY
// for a `persistent` toolbox (C9), the target the runner writes captured cookies
// + localStorage into. READ-BEFORE-CREATE and NEVER-OVERWRITE is the whole point,
// mirroring mintBrowserToken: an existing Secret — populated by the runner on a
// prior turn, and KEPT across reap — is left exactly as it is, so a re-reconcile
// and a reap/wake never clobber the content the runner is the sole owner of.
// Only when the Secret is absent is an empty one created (with the adoption label
// for consistency with the other per-session Secrets). A Create race is benign:
// AlreadyExists means a concurrent writer (the operator or the runner) already
// landed it, and either way the content must be preserved, so the race is simply
// swallowed rather than re-read.
//
// Called ONLY for a persistent toolbox; an ephemeral one gets no state Secret at
// all, so there is nothing to inject on its wake and nothing to capture.
func (r *Reconciler) ensureBrowserStateSecret(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, rt spiceboxv1alpha1.ResolvedBrowserToolbox) error {
	name := BrowserStateSecretName(sess, rt.Ref)
	key := types.NamespacedName{Namespace: sess.Namespace, Name: name}
	existing, err := r.getSecret(ctx, key)
	switch {
	case err == nil:
		// Already present — preserve the runner-written content verbatim. But
		// the runner may update this Secret, and an update can drop the owner
		// reference that deletes it with the session; put it back if it is
		// gone, touching nothing else, so captured cookies and localStorage
		// cannot outlive the session. (A patch grant would not prevent this
		// either: patch can rewrite metadata too, so the reconciler is what
		// keeps the reference.)
		return r.reassertSessionOwner(ctx, sess, existing)
	case errors.IsNotFound(err):
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: sess.Namespace,
				Labels: map[string]string{
					"agentprimitives.authzed.com/agentsession": sess.Name,
					labelBrowserToolbox:                        rt.Ref,
				},
				OwnerReferences: sessionOwnerRef(sess),
			},
			Type: corev1.SecretTypeOpaque,
			// No Data: the operator creates it EMPTY; the runner is the sole writer.
		}
		adoptguard.WithAdoptedLabel(sec)
		if createErr := r.Client.Create(ctx, sec); createErr != nil && !errors.IsAlreadyExists(createErr) {
			return fmt.Errorf("create browser state Secret %q: %w", name, createErr)
		}
		return nil
	default:
		return fmt.Errorf("get browser state Secret %q: %w", name, err)
	}
}

// ensureBrowserNetworkPolicy stamps (SSA) one per-session browser pod's
// NetworkPolicy. Called BEFORE the pod is created so an enforcing CNI never sees
// an unconstrained browser pod. BuildBrowserNetworkPolicy returns nil when
// per-session network policies are disabled, in which case this is a no-op
// (mirrors every other ensure*NetworkPolicy's disabled behavior).
func (r *Reconciler) ensureBrowserNetworkPolicy(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, rt spiceboxv1alpha1.ResolvedBrowserToolbox) error {
	np := BuildBrowserNetworkPolicy(sess, rt, r.Netpol)
	if np == nil {
		return nil
	}
	var existing networkingv1.NetworkPolicy
	switch err := r.Client.Get(ctx, client.ObjectKeyFromObject(np), &existing); {
	case err == nil:
		if oerr := r.checkBrowserObjectOwner(ctx, sess, &existing, "browser NetworkPolicy"); oerr != nil {
			return oerr
		}
	case !errors.IsNotFound(err):
		return fmt.Errorf("get browser NetworkPolicy %q: %w", np.Name, err)
	}
	if err := r.Client.Patch(ctx, np,
		client.Apply, client.ForceOwnership, client.FieldOwner(netpolFieldOwner),
	); err != nil {
		return fmt.Errorf("apply browser NetworkPolicy %q: %w", np.Name, err)
	}
	return nil
}

// ensureBrowserPolicyConfigMap writes the gate's policy document (the JSON the
// gate reloads) into the per-session ConfigMap. Idempotent and WRITE-IF-DIFFERENT:
// a byte-identical re-reconcile is a no-op, so the ConfigMap's resourceVersion —
// and the mounted policy the gate watches — never churns.
func (r *Reconciler) ensureBrowserPolicyConfigMap(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, rt spiceboxv1alpha1.ResolvedBrowserToolbox) error {
	raw, err := json.Marshal(BuildBrowserPolicyDoc(rt))
	if err != nil {
		return fmt.Errorf("marshal browser policy for %q: %w", rt.Ref, err)
	}
	name := BrowserPolicyConfigMapName(sess, rt.Ref)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: sess.Namespace,
			Labels: map[string]string{
				"agentprimitives.authzed.com/agentsession": sess.Name,
				labelBrowserToolbox:                        rt.Ref,
			},
			OwnerReferences: sessionOwnerRef(sess),
		},
		Data: map[string]string{browserPolicyConfigMapKey: string(raw)},
	}
	adoptguard.WithAdoptedLabel(cm)
	if err := r.Client.Create(ctx, cm); err != nil {
		if !errors.IsAlreadyExists(err) {
			return fmt.Errorf("create browser policy ConfigMap %q: %w", name, err)
		}
		existing, getErr := r.getConfigMap(ctx, types.NamespacedName{Namespace: sess.Namespace, Name: name})
		if getErr != nil {
			return fmt.Errorf("get browser policy ConfigMap %q: %w", name, getErr)
		}
		if oerr := r.checkBrowserObjectOwner(ctx, sess, existing, "browser policy ConfigMap"); oerr != nil {
			return oerr
		}
		// Write-if-different: an unchanged document is left exactly as is.
		if existing.Data[browserPolicyConfigMapKey] == string(raw) {
			return nil
		}
		existing.Data = map[string]string{browserPolicyConfigMapKey: string(raw)}
		if updErr := r.Client.Update(ctx, existing); updErr != nil {
			return fmt.Errorf("update browser policy ConfigMap %q: %w", name, updErr)
		}
	}
	return nil
}

// reconcileBrowserPod idempotently creates the per-session browser pod and
// reflects its readiness. Returns the PodIP once the pod is Ready (the runner
// then reaches the gate at http://<PodIP>:<GatePort>), or a Failure when the pod
// is wedged in a terminal container state. All-zero means "created, still
// starting, check again next pass". Mirrors reconcileSidecarPod minus token
// rotation — see browserPodState.
func (r *Reconciler) reconcileBrowserPod(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, rt spiceboxv1alpha1.ResolvedBrowserToolbox) (browserPodState, error) {
	desired, berr := BuildBrowserPod(sess, rt, r.BrowserImageRef, r.BrowserSandbox)
	if berr != nil {
		return browserPodState{}, berr
	}
	podKey := types.NamespacedName{Namespace: sess.Namespace, Name: desired.Name}
	if err := r.Client.Create(ctx, desired); err != nil && !errors.IsAlreadyExists(err) {
		return browserPodState{}, fmt.Errorf("create browser pod %q: %w", desired.Name, err)
	}
	var live corev1.Pod
	if err := r.Client.Get(ctx, podKey, &live); err != nil {
		if errors.IsNotFound(err) {
			// Created but not yet observable in the cache; reflect next pass.
			return browserPodState{}, nil
		}
		return browserPodState{}, fmt.Errorf("get browser pod %q: %w", desired.Name, err)
	}
	if oerr := r.checkBrowserObjectOwner(ctx, sess, &live, "browser pod"); oerr != nil {
		return browserPodState{}, oerr
	}
	if podReady(&live) && live.Status.PodIP != "" {
		return browserPodState{PodIP: live.Status.PodIP}, nil
	}
	// Not Ready. Distinguish "still starting" from "will never start" so the
	// caller can tell the agent and the user WHY the browser is missing. The
	// classification is the separate-pod sidecar's, in the same order and for
	// the same reasons (see reconcileSidecarPod): a terminal container state,
	// then a crash loop caught between back-offs, then a pod that is evicted,
	// unschedulable or never passes readiness and has outlived its deadline.
	// Without the last a browser pod that never becomes Ready would hold the
	// runner at the not-ready cadence forever with nothing said to anyone.
	if f := sidecarPodFailure(&live); f != nil {
		return browserPodState{Failure: f}, nil
	}
	if f := sidecarPodRestartingFailure(&live); f != nil {
		return browserPodState{Failure: f}, nil
	}
	return browserPodState{Failure: sidecarPodReadyDeadlineFailure(&live, r.now(), r.sidecarReadyDeadlineFor(sess, &live))}, nil
}

// cleanupOrphanedBrowserPods lists this session's pods and deletes any browser
// pod whose toolbox ref is NOT in currentRefs, together with that pod's
// NetworkPolicy and policy ConfigMap. The gate-token Secret is deliberately
// KEPT: a wake recreates the pod and reuses the same token (read-before-mint).
//
// Passing a nil/empty currentRefs (reapSessionPods) orphans every browser pod;
// passing the current resolved set (the main loop) reaps only a toolbox removed
// from the AgentClass mid-session. Mirrors cleanupOrphanedSidecarPods.
func (r *Reconciler) cleanupOrphanedBrowserPods(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, currentRefs map[string]bool) error {
	var podList corev1.PodList
	if err := r.Client.List(ctx, &podList,
		client.InNamespace(sess.Namespace),
		client.MatchingLabels{"agentprimitives.authzed.com/agentsession": sess.Name},
	); err != nil {
		return fmt.Errorf("list browser pods for session %q: %w", sess.Name, err)
	}
	logger := log.FromContext(ctx)
	var firstErr error
	for i := range podList.Items {
		pod := &podList.Items[i]
		ref, isBrowser := pod.Labels[labelBrowserToolbox]
		if !isBrowser {
			// Not a browser pod (runner, separate-pod sidecar, detector).
			continue
		}
		if currentRefs[ref] {
			continue // still in the resolved set — keep it.
		}
		if delErr := r.Client.Delete(ctx, pod); delErr != nil && !errors.IsNotFound(delErr) {
			logger.Info("cleanupOrphanedBrowserPods: delete pod failed",
				"session", sess.Namespace+"/"+sess.Name, "pod", pod.Name, "browsertoolbox", ref, "err", delErr.Error())
			if firstErr == nil {
				firstErr = fmt.Errorf("delete orphaned browser pod %q (ref %q): %w", pod.Name, ref, delErr)
			}
		} else {
			logger.Info("cleanupOrphanedBrowserPods: deleted orphaned browser pod",
				"session", sess.Namespace+"/"+sess.Name, "pod", pod.Name, "browsertoolbox", ref)
		}
		// Reap the pod's NetworkPolicy + policy ConfigMap alongside it (by their
		// deterministic names). NotFound is tolerated; the token Secret is NOT
		// deleted — a wake reuses it.
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: sess.Namespace, Name: BrowserNetworkPolicyName(sess, ref)}}
		if delErr := r.Client.Delete(ctx, np); delErr != nil && !errors.IsNotFound(delErr) {
			logger.Info("cleanupOrphanedBrowserPods: NetworkPolicy delete failed",
				"session", sess.Namespace+"/"+sess.Name, "networkpolicy", np.Name, "browsertoolbox", ref, "err", delErr.Error())
			if firstErr == nil {
				firstErr = fmt.Errorf("delete orphaned browser NetworkPolicy %q (ref %q): %w", np.Name, ref, delErr)
			}
		}
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: sess.Namespace, Name: BrowserPolicyConfigMapName(sess, ref)}}
		if delErr := r.Client.Delete(ctx, cm); delErr != nil && !errors.IsNotFound(delErr) {
			logger.Info("cleanupOrphanedBrowserPods: ConfigMap delete failed",
				"session", sess.Namespace+"/"+sess.Name, "configmap", cm.Name, "browsertoolbox", ref, "err", delErr.Error())
			if firstErr == nil {
				firstErr = fmt.Errorf("delete orphaned browser ConfigMap %q (ref %q): %w", cm.Name, ref, delErr)
			}
		}
	}
	return firstErr
}

// reassertSessionOwner restores sess's owner reference on sec when it is
// missing, with a merge patch of the owner references only.
func (r *Reconciler) reassertSessionOwner(ctx context.Context, sess *spiceboxv1alpha1.AgentSession, sec *corev1.Secret) error {
	want := sessionOwnerRef(sess)
	for _, ref := range sec.OwnerReferences {
		if ref.UID == sess.UID {
			return nil
		}
	}
	before := sec.DeepCopy()
	sec.OwnerReferences = append(sec.OwnerReferences, want...)
	if err := r.Client.Patch(ctx, sec, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("restore the session owner reference on Secret %q: %w", sec.Name, err)
	}
	log.FromContext(ctx).Info("restored the session owner reference on a browser state Secret", "secret", sec.Name)
	return nil
}
