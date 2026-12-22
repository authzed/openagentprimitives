package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,categories={authzed,spicebox},shortName=btb
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.access.mode`
// +kubebuilder:printcolumn:name="Interaction",type=string,JSONPath=`.spec.interaction`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +genclient
//
// BrowserToolbox declares a per-session browser the agent can drive: which
// sites it may reach and whether the LLM may act on the page or only read it.
//
// Namespaced. An AgentClass references it via AgentClassBrowserToolboxRef,
// and the AgentSession reconciler resolves the referenced spec into
// status.resolvedBrowserToolboxes on every reconcile (see
// ResolvedBrowserToolbox). The entry is not frozen at session start: an edit
// to spec.access reaches a running session's browser, because the gate that
// enforces the site policy reloads it. What a running session keeps is what
// its runner built when the browser pod came up, namely which tools are
// offered (spec.interaction) and the site list a tool checks before it asks
// the gate. Those follow an edit the next time the pod is created.
//
// What the site policy protects against: the hostname allowlist/blocklist is
// enforced by the gate, the proxy Chrome is configured to send all of its
// traffic through. It holds against a misbehaving agent (one that navigates,
// or is prompted into navigating, somewhere it should not), not against a
// compromised Chrome renderer. Chrome shares the gate's network namespace,
// and the browser pod's NetworkPolicy allows TCP 80/443 to public IPs, so
// code that takes over the renderer can dial a public host directly without
// going through the gate. On a cluster whose CNI does not enforce
// NetworkPolicy (kindnet, Docker Desktop), the gate is the only egress
// barrier, private and link-local ranges included. An egress proxy outside
// the pod, which would make the allowlist hold at the network layer, is
// planned.
//
// Phase A deliberately ships a narrow field subset: Access covers only an
// explicit allowlist/blocklist of sites (Task 1's pkg/tools/browserpolicy
// decides admission from it), Interaction is act/readonly, and State is
// pinned to "ephemeral" -- there is no persistent browser profile/identity
// yet. Those arrive in later phases (identity-sourced sites in Phase B,
// persistent state in Phase C) as additive fields, not a breaking change to
// this spec.
//
// Trust model. A compromised runner can read the bound identity's website
// logins: its Role grants get on exactly those credential Secrets, by name.
// A code a person types for request_human_step is authorized by the
// login-step card, and is typed only into a page on a host the session holds
// web_host act on. Who marked a site unattended is the API server's
// authenticated username, so it relies on the cluster's username prefixes
// (system:, system:serviceaccount:), and a GitOps controller is recorded as
// its own service account.
type BrowserToolbox struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Two Phase B rules live here rather than on BrowserToolboxSpec/BrowserAccess
	// (see that type's doc comment for why): this field is the ONE place a CRD
	// validation marker is legal, because BrowserToolboxSpec is also embedded
	// by value into AgentSession.status.resolvedBrowserToolboxes[].Spec, and a
	// rule reachable from a status path trips both the status-CEL guard and the
	// apiserver's rule-cost budget across that unbounded array. Precedent:
	// workshop_types.go:44-66 attaches its XValidation rules the same way, on
	// the field, not the type.
	// +kubebuilder:validation:XValidation:rule="self.access.mode != 'blocklist' || (!has(self.access.identity) && !self.access.identitySites)",message="a blocklist (general-access) browser cannot carry an identity or identitySites"
	// +kubebuilder:validation:XValidation:rule="!self.access.identitySites || has(self.access.identity)",message="identitySites requires identity"
	// A Phase C rule, same reasoning as the two above: an `unattended` site's
	// web_host#act grant is bound at session start without asking a person,
	// for a bound identity's browsing session, so it needs both an allowlist (a
	// blocklist's "every site but these" shape names no site to grant) and a
	// bound identity (the grant stands in for that identity's own sign-in).
	// `has(self.access.sites)` comes first because sites is optional: a toolbox
	// with none (an allowlist fed only by its identity's sites, or one whose
	// last site was removed) has no such key, and without the guard the rule
	// errors instead of passing, which CEL treats as a refusal of the object.
	// +kubebuilder:validation:XValidation:rule="!has(self.access.sites) || !self.access.sites.exists(s, s.unattended) || (self.access.mode == 'allowlist' && has(self.access.identity))",message="an unattended site requires access.mode=allowlist and access.identity"
	// A Phase C (Task C9) rule, same field-scoped reasoning as the four above: an
	// explicit state=persistent captures cookies + localStorage into a per-session
	// Secret that survives reap, which is only legitimate for a credentialed
	// (identity-bound) browser -- a general browser has nothing to keep and a
	// long-lived profile of arbitrary-site cookies is only a tracking surface
	// (spec §1.2, §1.4). An UNSET state is left to the AgentSession snapshot to
	// default (persistent iff an identity is bound, else ephemeral), so the rule
	// short-circuits on absence; it fires only on an EXPLICIT persistent.
	// +kubebuilder:validation:XValidation:rule="!has(self.state) || self.state != 'persistent' || has(self.access.identity)",message="a persistent browser requires access.identity"
	Spec   BrowserToolboxSpec   `json:"spec,omitempty"`
	Status BrowserToolboxStatus `json:"status,omitempty"`
}

// Browser session-state kinds (BrowserToolboxSpec.State). The CRD states the
// legal set as a kubebuilder Enum marker on that field; these constants are the
// Go-side source of truth the AgentSession snapshot defaulting (controller.go),
// the state-Secret lifecycle (browserpod.go), and the runner's capture/inject
// wiring compare against, so a literal "persistent"/"ephemeral" never drifts.
//
// The field is INTENTIONALLY not defaulted at admission (no kubebuilder:default):
// the effective value is identity-driven and resolved in code at the snapshot
// (spec §1.4), so an unset field must stay distinguishably empty at the API --
// a static default would mask the identity-driven one.
const (
	// BrowserStateEphemeral: a clean profile every pod boot; nothing captured.
	BrowserStateEphemeral = "ephemeral"
	// BrowserStatePersistent: cookies + localStorage for the effective sites are
	// captured into a per-session Secret and re-injected across reap/wake.
	BrowserStatePersistent = "persistent"
)

// +kubebuilder:object:root=true
//
// BrowserToolboxList is a list of BrowserToolbox.
type BrowserToolboxList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BrowserToolbox `json:"items"`
}

// BrowserToolboxSpec is deliberately not annotated with a CEL XValidation
// rule: this type is embedded by value into AgentSession's
// status.resolvedBrowserToolboxes snapshot (see ResolvedBrowserToolbox.Spec),
// and a CEL rule reachable from a status path both trips the status-CEL guard
// and risks the apiserver's CRD rule-cost budget across that unbounded status
// array -- the same reasoning SidecarToolboxSpec documents. Field-level
// markers (Enum, Pattern, default) are the validation surface here.
type BrowserToolboxSpec struct {
	// Access is the site allowlist/blocklist the browser's egress is
	// evaluated against.
	Access BrowserAccess `json:"access"`

	// Interaction gates whether the LLM may act on the page (click, type,
	// navigate) or only read its rendered content.
	//   act      -- full interaction.
	//   readonly -- observation only; no mutating actions are dispatched.
	// +kubebuilder:validation:Enum=act;readonly
	// +kubebuilder:default=act
	Interaction string `json:"interaction,omitempty"`

	// State selects how the browser's session state (cookies, storage) is
	// retained across turns: "persistent" captures cookies + localStorage for the
	// effective sites into a per-session Secret and re-injects them across reap and
	// wake (spec §1.4); "ephemeral" keeps a clean profile every pod boot and
	// captures nothing. An explicit "persistent" requires access.identity (the
	// field-scoped XValidation rule on BrowserToolbox.Spec).
	//
	// DELIBERATELY NOT DEFAULTED at admission. An unset value is resolved in code
	// at the AgentSession snapshot (controller.go) to "persistent" when an identity
	// is bound and "ephemeral" otherwise -- a static kubebuilder default would mask
	// that identity-driven default, so the field is left omitempty and
	// enum-but-not-defaulted so an unset field stays distinguishably empty.
	// +kubebuilder:validation:Enum=ephemeral;persistent
	State string `json:"state,omitempty"`

	// ActionReview configures how the browser's acting calls are reviewed
	// before they run. Every click, type, press, select and submit is judged:
	// actions that plainly change nothing proceed, and everything else is put
	// to a model that answers whether a person should approve it first. When
	// the model says so, cannot be reached, or answers out of form, a person is
	// asked.
	// +optional
	ActionReview *BrowserActionReview `json:"actionReview,omitempty"`
}

// BrowserActionReview configures the model that reviews browser actions.
type BrowserActionReview struct {
	// Model is the model id that reviews actions, from the session's own model
	// provider. Unset means the operator's default for that provider
	// (settings defaults.authz.browserActionReviewModel), else that provider's
	// fast model. Each candidate must pass the settings' deniedModels and
	// model catalog; when none is set or permitted, the session's own model
	// reviews, and the toolbox's ReviewModelResolved condition says so.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Model string `json:"model,omitempty"`
}

// BrowserAccess is the egress policy a BrowserToolbox's browser is evaluated
// against. Mode selects allowlist or blocklist semantics (literal values
// agree with pkg/tools/browserpolicy.ModeAllowlist/ModeBlocklist); Sites is
// the list Mode interprets.
type BrowserAccess struct {
	// Mode is "allowlist" (only Sites are reachable) or "blocklist" (every
	// site except Sites is reachable).
	// +kubebuilder:validation:Enum=allowlist;blocklist
	Mode string `json:"mode"`

	// Sites is the set of hosts Mode interprets. Matching is suffix-by-label
	// unless Exact is set: a Site with Host "example.com" also matches
	// "www.example.com" and "a.b.example.com", but never a lookalike like
	// "notexample.com" -- pkg/tools/browserpolicy.Match does label-boundary
	// comparison, not a raw string suffix check. Exact pins the entry to the
	// literal host only.
	// +optional
	// +listType=map
	// +listMapKey=host
	Sites []BrowserSite `json:"sites,omitempty"`

	// Identity is the name of an AgentIdentity (in this BrowserToolbox's
	// namespace) carrying a directCredentials credential this browser binds
	// to -- a Phase B addition. Allowlist-only: the two XValidation rules on
	// BrowserToolbox.Spec refuse it under Mode=blocklist, because a
	// general-access browser has no legitimate use for a credential
	// reference. Identity name syntax and existence are not checked here --
	// that is the Task 7 BrowserToolbox reconciler's job (Valid=False when
	// the reference is missing or has no directCredentials credential).
	//
	// MinLength=1 makes an explicit `identity: ""` unrepresentable. CEL's
	// has() only asks whether a field was set, so without it an explicit empty
	// string satisfied the persistent-requires-identity rule above while every
	// Go reader treats "" as no identity bound, granting a reap-surviving
	// cookie jar to a browser with no identity.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Identity string `json:"identity,omitempty"`

	// IdentitySites, when true, folds every host Identity's directCredentials
	// catalog lists into this allowlist, alongside any explicit Sites -- a
	// Phase B addition. Requires Identity to be set (enforced by the second
	// XValidation rule on BrowserToolbox.Spec). This field only records the
	// bit; deriving the actual host names from the identity's source happens
	// in the AgentSession reconciler (DeriveBrowserEffectiveSites, Task 7) and
	// is recorded onto status, not here.
	// +optional
	// +kubebuilder:default=false
	IdentitySites bool `json:"identitySites,omitempty"`
}

// BrowserSite is one host entry in a BrowserAccess list.
type BrowserSite struct {
	// Host is the DNS hostname this entry covers, matched suffix-by-label
	// (see BrowserAccess.Sites) unless Exact is set.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`

	// Exact pins this entry to the literal Host only, disabling the default
	// suffix-by-label subdomain match.
	// +optional
	Exact bool `json:"exact,omitempty"`

	// Unattended grants the session act on this site without asking a person.
	// It removes the question and nothing else: at session start the runner
	// binds the grant through the same path an approved request uses, so the
	// AgentClass slot's occupancy, preconditions and expiry all apply to it,
	// only the sites that set this field are covered, and the grant is recorded
	// as an authorization decision naming this BrowserToolbox as what granted
	// it, and the person who marked the site unattended. That person is
	// captured at admission by the operator's webhook, from the requester the
	// API server authenticated, and kept in the
	// agentprimitives.authzed.com/unattended-marked-by annotation, which a
	// client cannot set. A site that is not granted this way (the slot refused it, say) is
	// asked about like any other. The grant is for the literal Host, whether
	// or not Exact is set: an unattended "example.com" grants act on
	// example.com, and a subdomain such as www.example.com, which the site's
	// suffix match still lets the browser reach, is asked about on its first
	// acting call. List each host that should run unattended as its own site.
	// It covers access to the site only: a class
	// that requires an approved plan still requires one, and its plan gate asks
	// a person for a phase even when every site in it is unattended. The third
	// field-scoped XValidation rule on
	// BrowserToolbox.Spec requires access.mode=allowlist and access.identity
	// whenever any site sets this, so an unattended grant is always for a
	// specific, bound-identity session and never for a general-access
	// (blocklist) browser.
	//
	// The default marker below lands a structural default on every site, even
	// one that omits the field entirely -- without it, the third XValidation
	// rule's `s.unattended` on a plain site with no explicit value errors
	// evaluation ("no such key: unattended") instead of reading false, and
	// CEL's fail-closed-on-error semantics then refuse EVERY BrowserToolbox
	// create, not just an unattended one.
	// +optional
	// +kubebuilder:default=false
	Unattended bool `json:"unattended,omitempty"`
}

// BrowserToolboxStatus is intentionally minimal in Phase A: a condition set
// and the generation it reflects. There is no admission-time probe the way
// SidecarToolbox has one -- a BrowserToolbox has no image to reach; its own
// validity is purely a function of its spec.
type BrowserToolboxStatus struct {
	// ObservedGeneration is the spec generation this status reflects.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions carries this BrowserToolbox's Valid condition, and the
	// diagnostic ReviewModelResolved condition: whether every AgentClass that
	// uses the toolbox resolves a model to review its browser actions.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

func init() {
	SchemeBuilder.Register(&BrowserToolbox{}, &BrowserToolboxList{})
}
