package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/authzed/openagentprimitives/pkg/agent/renderinput"
	"github.com/authzed/openagentprimitives/pkg/agent/tool"
	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelassets"
	"github.com/authzed/openagentprimitives/pkg/channels/channelevents"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/artifacts"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// uiResourceStatusWriter is the subset of StatusPatcher that applyUIResource
// needs to record a durable status.activeWidgets ref. Defined here (mirroring
// secretOutputStatusWriter in loop_secretout.go) so tests can provide a minimal
// stub without constructing a full StatusPatcher/k8s client.
type uiResourceStatusWriter interface {
	AppendActiveWidget(ctx context.Context, ref spiceboxv1alpha1.WidgetRef) error
}

// uiResourceDeps bundles the backend wiring applyUIResource needs to turn a
// widget into a durable artifact. Client and Artifacts are Loop.Client /
// Loop.Artifacts (either may be nil — see their doc comments); Inputs is
// Loop.RenderInputs; Status is Loop.Status (satisfies uiResourceStatusWriter);
// PollInterval <= 0 defaults to uiResourcePollInterval.
type uiResourceDeps struct {
	Client       k8sclient.Client
	Artifacts    *artifacts.Service
	Inputs       renderinput.Uploader
	Status       uiResourceStatusWriter
	PollInterval time.Duration
	// Mu, when set, is held while a widget is recorded and offered. A widget's
	// own refresh does that off the loop goroutine, and AppendActiveWidget reads
	// the list before writing it.
	Mu sync.Locker
}

// uiResourcePollInterval / uiResourceRenderTimeout mirror artifact_prepare's
// defaults (250ms poll, generous ceiling). mcpui is an identity (pass-
// through) renderer — no sanitize/CSP work — so the operator's
// artifactrender controller completes it near-instantly in practice; the
// timeout is a safety ceiling, not an expected wait.
const (
	uiResourcePollInterval  = 250 * time.Millisecond
	uiResourceRenderTimeout = 30 * time.Second
)

// applyUIResource reacts to a tool result carrying an interactive ui:// widget
// (Result.UIResource, set by MCP dispatch). r.Content already holds a trusted,
// LLM-safe summary saying the widget was shown; it is left alone when that is
// true, and a note is appended when the widget could not be stored, so the agent
// does not tell the user about a page they cannot see. The side-band field is
// always cleared before returning, on every path, so the widget HTML never
// leaks to a later dispatch or reaches the LLM.
//
// Three things happen, in order, for a non-nil UIResource:
//
//  1. Persist: the widget's raw HTML becomes a durable artifact through the
//     same ArtifactRender CR → operator → artifactstore pipeline
//     artifact_prepare uses (create the CR with Kind:"mcpui" — the identity
//     renderer, pkg/channels/channelassets/mcpui — poll to Ready,
//     FinalizeRevision). Failure (deps.Client/deps.Artifacts nil, CR
//     create/poll/finalize error, a page over channelassets.MaxWidgetBytes)
//     degrades: logged, noted in r.Content, no durable ref, no widget_offer —
//     but step 3 still runs, because the escalation anchor should open the page
//     even when this widget failed to persist.
//  2. Record + signal: the artifact ref is appended to status.activeWidgets
//     (durable — a user clicking the anchor minutes later still sees it),
//     taking the place of an earlier widget with the same widgetKey, and a
//     KindWidgetOffer envelope is published (live). Unlike step 3 this is NOT
//     soft-muted: every persisted widget gets its own ref + live offer.
//  3. Escalate: the KindSessionViewOffer anchor publish, unconditional on step
//     1/2's outcome. escalated soft-mutes it to at most one anchor per
//     escalation window (the caller's *Loop, for the life of one Run) — a later
//     widget in the same window skips the repost, but still completes 1 and 2.
func applyUIResource(
	ctx context.Context,
	deps uiResourceDeps,
	publish channelevents.PublishFunc,
	signer *channelevents.EnvelopeSigner,
	ns, name string,
	sessionUID types.UID,
	escalated *bool,
	r tool.Result,
) tool.Result {
	if r.UIResource == nil {
		return r
	}
	widget := r.UIResource
	r.UIResource = nil

	logger := ctrllog.FromContext(ctx)
	sessionRef := ns + "/" + name
	const rendererKind = "mcpui"

	switch {
	case deps.Client == nil || deps.Artifacts == nil:
		logger.Info("widget_offer: no persistence backend wired; widget not durably stored",
			"session", sessionRef)
		r.Content = withWidgetNote(r.Content, widgetNotSavedNote)
	default:
		key := widgetKey(ctx, widget)
		artifactID, err := persistWidget(ctx, deps, ns, name, sessionUID, widget, key)
		if err != nil {
			logger.Info("widget_offer: persisting widget failed; session_view_offer anchor still published",
				"session", sessionRef, "tool", widget.Tool, "bytes", len(widget.HTML), "err", err.Error())
			note := widgetNotSavedNote
			if errors.Is(err, channelassets.ErrTooLarge) {
				note = fmt.Sprintf("The interactive widget was NOT shown to the user: its page is %s and the limit is %s. Ask for a smaller one, for example with less embedded data.",
					humanize.IBytes(uint64(len(widget.HTML))), humanize.IBytes(uint64(channelassets.MaxWidgetBytes)))
			}
			r.Content = withWidgetNote(r.Content, note)
		} else {
			if deps.Mu != nil {
				deps.Mu.Lock()
				defer deps.Mu.Unlock()
			}
			if deps.Status != nil {
				// Origin travels with the ref because the browser has to be
				// told which server authored this widget, and only the runner
				// knows: it is on the resource spec here and is dropped
				// everywhere downstream. webd resolves it back from this list
				// to pin the widget's app-tool calls to its own server.
				ref := spiceboxv1alpha1.WidgetRef{
					ArtifactID: artifactID, Tool: widget.Tool, RendererKind: rendererKind,
					Origin: widget.Origin,
				}
				if key != "" {
					now := metav1.Now()
					ref.Key, ref.RecordedAt, ref.LeadPage = key, &now, widget.LeadPage
				}
				if serr := deps.Status.AppendActiveWidget(ctx, ref); serr != nil {
					logger.Info("widget_offer: recording status.activeWidgets failed",
						"session", sessionRef, "artifactID", artifactID, "err", serr.Error())
				}
			}
			if publish != nil {
				if perr := signer.PublishOut(publish, ns, name, channelevents.KindWidgetOffer,
					channelevents.WidgetOfferPayload{ArtifactID: artifactID, Tool: widget.Tool, RendererKind: rendererKind, Key: key, LeadPage: key != "" && widget.LeadPage}); perr != nil {
					logger.Info("widget_offer: publish failed", "session", sessionRef, "err", perr.Error())
				}
			}
		}
	}

	// session_view_offer escalation anchor — soft-muted, unconditional on the
	// persistence outcome above; see the doc comment.
	if escalated != nil && *escalated {
		// Already escalated this window: no repost.
		return r
	}
	if publish == nil {
		logger.Info("session_view_offer: no publisher wired; widget escalation skipped",
			"session", sessionRef)
		return r
	}
	if err := signer.PublishOut(publish, ns, name, channelevents.KindSessionViewOffer,
		channelevents.SessionViewOfferPayload{SessionRef: sessionRef}); err != nil {
		logger.Info("session_view_offer: publish failed",
			"session", sessionRef, "err", err.Error())
		return r
	}
	if escalated != nil {
		*escalated = true
	}
	return r
}

// widgetNotSavedNote is fixed text: the underlying error is for the log, since
// the model can act only on whether the user saw the widget.
const widgetNotSavedNote = "The interactive widget was NOT shown to the user: it could not be saved. " +
	"Do not tell the user to look at it. You can call the tool once more, or answer in text."

// withWidgetNote appends note to a tool result's content.
func withWidgetNote(content, note string) string {
	if content == "" {
		return note
	}
	return content + "\n\n" + note
}

// uiDeps returns the loop's widget backend. l.Status is a *StatusPatcher, so it
// is assigned only when non-nil: a nil one in the interface field would pass
// applyUIResource's nil check and then panic.
func (l *Loop) uiDeps() uiResourceDeps {
	deps := uiResourceDeps{Client: l.Client, Artifacts: l.Artifacts, Inputs: l.RenderInputs, Mu: &l.widgetsMu}
	if l.Status != nil {
		deps.Status = l.Status
	}
	return deps
}

func (l *Loop) sessionUID() types.UID {
	if l.AgentSession == nil {
		return ""
	}
	return l.AgentSession.UID
}

// saveWidgetRefresh handles a ui:// page returned by an app tool: a widget's
// refresh button. The new page is saved and takes the widget's place for
// everyone viewing the session, through the same path as a widget the agent
// showed. Without this it would be dropped, and only a later agent run could
// update what other viewers see.
//
// It updates and never adds. The page must carry the key of a widget this
// session already shows, so a viewer's clicks cannot fill the session with
// widgets or push another one out. Keys cover the server's origin, so it can
// only be the calling server's own widget.
//
// The save runs in the background: the caller already has its answer, and
// rendering can take longer than a browser waits. One save per key runs at a
// time; a click during it is dropped, as the page being saved is as new.
// maxCallsPerMin has already been applied to the call itself.
func (l *Loop) saveWidgetRefresh(ctx context.Context, origin string, widget *tool.UIResourceSpec) {
	logger := ctrllog.FromContext(ctx).WithValues("session", l.SessionKey.Namespace+"/"+l.SessionKey.Name, "origin", origin)
	key := widgetKey(ctx, widget)
	if key == "" || widget.Origin != origin || l.Client == nil {
		logger.Info("app tool returned a page that does not replace a widget; not saved", "uri", widget.URI)
		return
	}
	if _, busy := l.widgetRefreshes.LoadOrStore(key, struct{}{}); busy {
		logger.Info("app tool returned a page while an earlier one is being saved; not saved", "uri", widget.URI)
		return
	}
	go func() {
		defer l.widgetRefreshes.Delete(key)
		defer func() {
			if r := recover(); r != nil {
				logger.Info("saving a refreshed widget panicked", "err", fmt.Sprint(r))
			}
		}()
		var sess spiceboxv1alpha1.AgentSession
		if err := l.Client.Get(ctx, k8sclient.ObjectKey{Namespace: l.SessionKey.Namespace, Name: l.SessionKey.Name}, &sess); err != nil {
			logger.Info("saving a refreshed widget: reading the session failed", "err", err.Error())
			return
		}
		if !slices.ContainsFunc(sess.Status.ActiveWidgets, func(w spiceboxv1alpha1.WidgetRef) bool { return w.Key == key }) {
			logger.Info("app tool returned a page for a widget this session does not show; not saved", "uri", widget.URI)
			return
		}
		// Already escalated: whoever clicked is looking at the page, so no
		// "open the session view" message is posted to the channel.
		escalated := true
		applyUIResource(ctx, l.uiDeps(), l.EchoPublish, l.EnvelopeSigner, l.SessionKey.Namespace, l.SessionKey.Name,
			l.sessionUID(), &escalated, tool.Result{UIResource: widget})
	}()
}

// persistWidget creates an ArtifactRender{Kind:"mcpui"} CR for widget, polls
// it to Ready/Failed, and finalizes the revision — mirroring the
// CR-create+poll+finalize dance in pkg/agent/tool/meta/artifact_prepare.go.
// key is the widget's widgetKey, labelled onto the render so the operator can
// tell which renders a later one replaces. Returns the finalized artifact head
// ID.
func persistWidget(ctx context.Context, deps uiResourceDeps, ns, name string, sessionUID types.UID, widget *tool.UIResourceSpec, key string) (string, error) {
	if size := int64(len(widget.HTML)); size > channelassets.MaxWidgetBytes {
		return "", fmt.Errorf("%w: widget page is %d bytes, limit %d", channelassets.ErrTooLarge, size, channelassets.MaxWidgetBytes)
	}
	scope := memory.Scope{Kind: "session", ID: ns + "/" + name}
	headID := deps.Artifacts.NewArtifactID()

	suffix, err := widgetCRSuffix()
	if err != nil {
		return "", fmt.Errorf("generate CR name suffix: %w", err)
	}
	cr := artifacts.NewRender(fmt.Sprintf("arw-%s-%s", name, suffix), ns, name, sessionUID, headID,
		spiceboxv1alpha1.ArtifactRenderSpec{
			Kind:           "mcpui",
			Filename:       "widget.html",
			TimeoutSeconds: int32(uiResourceRenderTimeout / time.Second),
			CSP:            widgetDeclaredCSP(ctx, widget.Meta),
		}, nil)
	if key != "" {
		cr.Labels[artifacts.LabelWidgetKey] = key
	}
	if err := renderinput.Create(ctx, deps.Client, deps.Inputs, name, cr, widget.HTML); err != nil {
		return "", fmt.Errorf("create ArtifactRender: %w", err)
	}

	pollInterval := deps.PollInterval
	if pollInterval <= 0 {
		pollInterval = uiResourcePollInterval
	}
	deadline := time.Now().Add(uiResourceRenderTimeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var fresh spiceboxv1alpha1.ArtifactRender
		if err := deps.Client.Get(ctx, k8sclient.ObjectKeyFromObject(cr), &fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return "", fmt.Errorf("ArtifactRender vanished before completion")
			}
			time.Sleep(pollInterval)
			continue
		}
		switch fresh.Status.Phase {
		case spiceboxv1alpha1.ArtifactRenderPhaseReady:
			rev, err := deps.Artifacts.FinalizeRevision(ctx, scope, &fresh)
			if err != nil {
				return "", fmt.Errorf("render Ready but recording the revision failed: %w", err)
			}
			return rev.ArtifactID, nil
		case spiceboxv1alpha1.ArtifactRenderPhaseFailed:
			return "", fmt.Errorf("%s — %s", fresh.Status.FailureReason, fresh.Status.FailureMessage)
		}
		time.Sleep(pollInterval)
	}
	return "", fmt.Errorf("timed out waiting for ArtifactRender to complete")
}

// metaReplaceKey is the resource `_meta` key a widget sets to true to be
// updated in place: the next widget from the same server with the same ui://
// address replaces it.
//
// It is opt-in because the address alone does not say which is meant. Servers
// commonly return one constant address for every call of a tool, so replacing on
// the address would make a second chart silently delete the first.
const metaReplaceKey = "agentprimitives.authzed.com/replace"

// widgetKey returns the v1alpha1.WidgetRef.Key for widget, or "" when it did
// not opt in through metaReplaceKey, or carries no origin or address to
// identify it by. The digest covers the origin, so a server can only ever name
// its own widgets, and keeps an untrusted address of any length usable as a
// label value.
func widgetKey(ctx context.Context, widget *tool.UIResourceSpec) string {
	if len(widget.Meta) == 0 || widget.Origin == "" || widget.URI == "" {
		return ""
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(widget.Meta, &parsed); err != nil {
		// widgetDeclaredCSP logs the malformed _meta itself.
		return ""
	}
	raw, ok := parsed[metaReplaceKey]
	if !ok {
		return ""
	}
	var replace bool
	if err := json.Unmarshal(raw, &replace); err != nil {
		ctrllog.FromContext(ctx).Info("widget_offer: _meta replace flag is not a boolean; keeping the widget separate",
			"origin", widget.Origin, "err", err.Error())
		return ""
	}
	if !replace {
		return ""
	}
	sum := sha256.Sum256([]byte(widget.Origin + "\x00" + widget.URI))
	return hex.EncodeToString(sum[:16])
}

// widgetDeclaredCSP looks for the mcp-ui / MCP Apps `_meta.ui.csp` shape —
// {"ui":{"csp":{"connectDomains":[...],"resourceDomains":[...],"frameDomains":[...]}}}
// — in a widget's MCP-server-authored, therefore untrusted, `_meta`. Returns nil
// (never an error) when rawMeta is empty, malformed, or carries no `ui.csp`: the
// restrictive default CSP (buildWidgetCSP(nil, …)) is the safe fallback, so a
// malformed declaration degrades to "no extra domains" rather than failing
// widget persistence. A parse failure is logged for operator visibility.
func widgetDeclaredCSP(ctx context.Context, rawMeta json.RawMessage) *spiceboxv1alpha1.WidgetCSP {
	if len(rawMeta) == 0 {
		return nil
	}
	var parsed struct {
		UI struct {
			CSP *spiceboxv1alpha1.WidgetCSP `json:"csp"`
		} `json:"ui"`
	}
	if err := json.Unmarshal(rawMeta, &parsed); err != nil {
		ctrllog.FromContext(ctx).Info("persistWidget: malformed _meta; falling back to restrictive default CSP",
			"err", err.Error())
		return nil
	}
	return parsed.UI.CSP
}

// widgetCRSuffix returns a 6-character random hex suffix for the
// ArtifactRender CR name, from the same crypto/rand source
// newUntrustedOutputNonce (loop_untrusted.go) uses.
func widgetCRSuffix() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
