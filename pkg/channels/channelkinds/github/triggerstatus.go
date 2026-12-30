package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github/checkruns"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/credkind/githubapp"
)

// Compile-time interface check.
var _ channelkinds.TriggerStatusReporter = Kind{}

// TriggerSurfaceKind names, generically, what this kind reports on. Pure — no
// Channel, no credentials, no I/O — because its caller is tool assembly, which
// decides whether to offer the trigger-status tools from the binding's kind
// name alone and must not pay a provider round trip to write a description.
func (Kind) TriggerSurfaceKind() string { return "a pull request's GitHub check run" }

// TriggerSurface implements channelkinds.TriggerStatusReporter: it returns a
// handle on the check run for the pull request this session is bound to.
//
// Everything it needs is already on the Channel and the binding — the App slug
// names the check run, and the binding key names the repository and the pull
// request, both written by this same kind's Translate when the webhook arrived.
// Nothing is taken from a caller, which is the point: an agent driving this
// surface supplies a verdict and nothing else.
//
// No I/O here, per the seam's contract. Credentials are extracted and validated
// (so a Secret missing a key is refused at assembly, where an operator sees it,
// rather than at the end of a review), but nothing is minted and nothing is
// called until the returned surface's own methods run.
func (Kind) TriggerSurface(
	ch *spiceboxv1alpha1.Channel,
	b *spiceboxv1alpha1.ChannelBinding,
	secrets channelkinds.WebhookSecrets,
	opts channelkinds.TriggerStatusOptions,
) (channelkinds.TriggerSurface, error) {
	if ch == nil || b == nil {
		return nil, fmt.Errorf("github: trigger status needs both a Channel and a binding")
	}
	// spec.github can be nil on a malformed Channel (ValidateSpec rejects that
	// shape). Refused rather than reported as "no trigger here": a github
	// session always has a pull request behind it, so silence would leave the
	// agent with no way to answer and nobody told why.
	if ch.Spec.GitHub == nil {
		return nil, fmt.Errorf("github: Channel %s/%s has no spec.github, so its check run cannot be named",
			ch.Namespace, ch.Name)
	}
	owner, repo, number, err := parseChannelKey(b.Key)
	if err != nil {
		return nil, fmt.Errorf("github: Channel %s/%s: %w", ch.Namespace, ch.Name, err)
	}
	surface, err := newCheckRunSurface(ch, checkruns.Repo{Owner: owner, Name: repo}, number, secrets, opts.ProviderAPIBaseURL)
	if err != nil {
		return nil, err
	}
	if err := surface.bindCohort(ch, b, opts); err != nil {
		return nil, err
	}
	return surface, nil
}

// bindCohort pins the surface to the workflow cohort a binding names, when it
// names one. A session started by a set of completed workflow runs answers for
// the exact revision those runs tested, on a check run of its own, rather than
// for whatever the pull request's head is by the time it concludes.
//
// The cohort is stated twice on such a binding — in its key and in its
// external facts — and both were written by this kind's own admission. They
// are required to agree, and a binding that carries only part of the set is
// refused rather than read as an ordinary pull-request binding: falling back
// would address the head commit's run, which is another session's.
func (s *checkRunSurface) bindCohort(ch *spiceboxv1alpha1.Channel, b *spiceboxv1alpha1.ChannelBinding, opts channelkinds.TriggerStatusOptions) error {
	revision, cohort := b.External["trigger_revision"], b.External["trigger_cohort"]
	_, keyCohort, hasCohort := strings.Cut(b.Key, "@")
	if !hasCohort && revision == "" && cohort == "" {
		return nil
	}
	if !hasCohort || !checkCohortPattern.MatchString(cohort) || cohort != keyCohort || !checkRevisionPattern.MatchString(revision) {
		return fmt.Errorf("github: CI-cohort binding needs matching cohort key and immutable revision")
	}
	s.revision, s.cohort = revision, cohort
	if opts.Reader == nil {
		return nil
	}
	reader, channel, binding, apiBaseURL := opts.Reader, client.ObjectKeyFromObject(ch), *b, minterBaseURL(opts.ProviderAPIBaseURL)
	s.revalidate = func(ctx context.Context, token string) error {
		return revalidateWorkflowCohort(ctx, reader, channel, &binding, &httpWorkflowProvider{
			token: token, baseURL: apiBaseURL, client: &http.Client{Timeout: 30 * time.Second},
		})
	}
	return nil
}

// newCheckRunSurface builds the surface for one pull request's check run.
// Shared by TriggerSurface (a session's binding) and ReportDeferral (a
// delivery that started no session), so both name, authenticate and address
// the same run the same way. ch.Spec.GitHub must be non-nil.
func newCheckRunSurface(ch *spiceboxv1alpha1.Channel, repo checkruns.Repo, number int, secrets channelkinds.WebhookSecrets, apiBaseURL string) (*checkRunSurface, error) {
	appID := string(secrets.Data["app-id"])
	privateKey := secrets.Data["private-key"]
	installationID := string(secrets.Data["installation-id"])
	var missing []string
	if appID == "" {
		missing = append(missing, "app-id")
	}
	if len(privateKey) == 0 {
		missing = append(missing, "private-key")
	}
	if installationID == "" {
		missing = append(missing, "installation-id")
	}
	if len(missing) > 0 {
		// Names the keys and nothing else. The private key in particular must
		// never reach an error string: these travel to logs and to tool
		// results.
		return nil, fmt.Errorf("github: Channel %s/%s: credentials Secret has no %s, so no installation token can be minted for its check run",
			ch.Namespace, ch.Name, strings.Join(missing, ", "))
	}

	return &checkRunSurface{
		repo:           repo,
		number:         number,
		name:           checkRunName(ch),
		appID:          appID,
		privateKey:     privateKey,
		installationID: installationID,
		minter:         githubapp.NewHTTPMinter(githubapp.WithBaseURL(minterBaseURL(apiBaseURL))),
		api:            checkruns.New(checkruns.WithBaseURL(apiBaseURL)),
	}, nil
}

// minterBaseURL resolves the minter's host. The minter's own default is the
// real API, and its WithBaseURL takes the value verbatim, so an empty
// override has to be turned back into "leave the default alone" here.
func minterBaseURL(apiBaseURL string) string {
	if apiBaseURL == "" {
		return "https://api.github.com"
	}
	return apiBaseURL
}

// checkRunName is the name the check run carries on the pull request.
//
// The App's slug, so the check reads as coming from the app a maintainer
// installed, and so this kind can find its OWN run again on a redelivery
// without matching on anything a person might have typed. Falls back to the
// Channel name only for a spec that somehow carries no slug, which keeps the
// find-or-create key non-empty rather than matching every unnamed run.
func checkRunName(ch *spiceboxv1alpha1.Channel) string {
	if slug := ch.Spec.GitHub.AppSlug; slug != "" {
		return slug
	}
	return ch.Name
}

// checkRunSurface is one pull request's check run, as this kind reports on it.
type checkRunSurface struct {
	repo   checkruns.Repo
	number int
	name   string

	// revision and cohort are set together by bindCohort, for a session a
	// workflow cohort started: the commit its runs tested, and the identity of
	// that set of runs, which is the check run's external id. Both empty for a
	// pull-request binding, which answers on the head commit's run.
	revision string
	cohort   string
	// revalidate reports whether the cohort is still the current one for its
	// pull request. Nil when the binding names no cohort, or the caller gave
	// no reader to check it with.
	revalidate func(ctx context.Context, token string) error

	appID          string
	privateKey     []byte
	installationID string

	minter githubapp.Minter
	api    *checkruns.Client
}

var _ channelkinds.TriggerSurface = (*checkRunSurface)(nil)

// Surface names this pull request's check run for a reader. Pure and free —
// it is called to build a tool result and a notice, and either would be a poor
// place for a provider round trip.
func (s *checkRunSurface) Surface() string {
	return fmt.Sprintf("the GitHub check run on %s#%d", s.repo, s.number)
}

// Claim opens the check run for the immutable cohort revision when configured,
// or the current PR head for a legacy binding, and reuses only that identity.
//
// The ordering matters and is not cosmetic. It reads first: a completed run for
// this commit means the pull request was already reviewed at this SHA and the
// delivery that woke this session is a repeat, so claiming again would replace
// a finished answer with "in progress". An in-progress run means a claim is
// already open — a concurrent delivery, or this session restarting — and a
// second one would leave two runs on the commit with no way for the next
// delivery to tell which is ours.
func (s *checkRunSurface) Claim(ctx context.Context) (channelkinds.TriggerClaim, error) {
	token, sha, existing, err := s.locate(ctx)
	if err != nil {
		return channelkinds.TriggerClaim{}, err
	}
	if existing != nil {
		if existing.Completed() {
			return channelkinds.TriggerClaim{
				Ref:       s.ref(existing.ID),
				Concluded: true,
				Outcome:   outcomeOf(existing),
				Target:    sha,
			}, nil
		}
		// A queued run is a deferral notice (Defer), not a claim: the review
		// it promised is starting now, so it says so rather than leaving
		// "deferred" on the PR for the length of the review.
		if existing.Status == "queued" {
			if err := s.api.Update(ctx, token, s.repo, existing.ID, checkruns.Write{
				Status:    "in_progress",
				StartedAt: time.Now().UTC().Format(time.RFC3339),
				Output: &checkruns.Output{
					Title:   "Review in progress",
					Summary: "The review this pull request was waiting for has started.",
				},
			}); err != nil {
				return channelkinds.TriggerClaim{}, fmt.Errorf("github: start deferred check run on %s#%d: %w", s.repo, s.number, err)
			}
		}
		return channelkinds.TriggerClaim{Ref: s.ref(existing.ID), Target: sha}, nil
	}

	run, err := s.api.Create(ctx, token, s.repo, checkruns.Write{
		Name:      s.name,
		HeadSHA:   sha,
		Status:    "in_progress",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		// Set at creation for a cohort binding, and only then: it is what
		// marks the run as a workflow cohort's from its first moment, so a
		// pull-request session sharing this App never mistakes it for its own.
		ExternalID: s.claimExternalID(),
	})
	if err != nil {
		return channelkinds.TriggerClaim{}, fmt.Errorf("github: open check run on %s#%d: %w", s.repo, s.number, err)
	}
	return channelkinds.TriggerClaim{Ref: s.ref(run.ID), Target: sha}, nil
}

// Defer leaves a QUEUED check run on the pull request's head saying its
// review is waiting, and why. It is the visible half of a deferral: without
// it the PR shows nothing at all, and when the delivery that would end the
// deferral never comes, nothing ever tells anyone.
//
// Queued rather than completed on purpose. A completed run would read as a
// verdict, and a neutral one would satisfy a required check — letting a PR
// that was never reviewed merge into the default branch if the delivery that
// starts its review is lost. Queued blocks a required check until a review
// concludes it, and Claim adopts this same run when that review starts.
//
// A run already on the head commit (an earlier notice, or a finished review
// of this commit) is left untouched: a notice must never overwrite an answer.
func (s *checkRunSurface) Defer(ctx context.Context, title, summary string) error {
	token, sha, existing, err := s.locate(ctx)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	if _, err := s.api.Create(ctx, token, s.repo, checkruns.Write{
		Name:    s.name,
		HeadSHA: sha,
		Status:  "queued",
		Output:  &checkruns.Output{Title: title, Summary: boundSummary(summary)},
	}); err != nil {
		return fmt.Errorf("github: record deferred review on %s#%d: %w", s.repo, s.number, err)
	}
	return nil
}

// Conclude writes the final answer onto the check run.
//
// Find-or-create, so it does not depend on Claim having run. That is what makes
// a missed claim harmless (the verdict still lands) and what lets a caller with
// no agent at all — an operator closing out a session that died — write an
// answer for a pull request nothing ever claimed.
//
// It overwrites a completed run in place, with one exception: could_not_finish
// never replaces a completed run whose conclusion blocks a required check
// (blocksRequiredCheck). That write would turn a blocking result `neutral`,
// which passes a required check, over problems nobody re-examined — the same
// hole Defer closes by staying queued. Nothing is written and the refusal names
// the result that stands. The exception is about the run being overwritten and
// nothing wider: a new push has a new head and so a different run, where
// could_not_finish lands as it always did.
//
// c.Target, when set, is the commit a Claim reported, and the answer lands on
// THAT commit's run rather than on the pull request's head. A push that arrives
// while the review runs moves the head, and re-reading it here would mark the
// new commit — which nobody reviewed — with the old commit's verdict; on a
// required check, a `clean` that way merges unreviewed code. The newer commit's
// run is left for the review its own push starts.
func (s *checkRunSurface) Conclude(ctx context.Context, c channelkinds.TriggerConclusion) error {
	conclusion, err := conclusionFor(c.Outcome)
	if err != nil {
		return err
	}
	if strings.TrimSpace(c.Summary) == "" {
		return fmt.Errorf("github: a check run conclusion needs a summary; an empty one tells a reader of %s#%d nothing", s.repo, s.number)
	}
	if err := validDetailsURL(c.DetailsURL); err != nil {
		return err
	}

	token, sha, existing, err := s.locateAt(ctx, c.Target)
	if err != nil {
		return err
	}
	if s.revalidate != nil {
		if err := s.revalidate(ctx, token); err != nil {
			// Only an established supersession is reported as one. A provider
			// or API server failure says nothing about currency: nothing is
			// written, and the caller is told to retry.
			if !errors.Is(err, errCohortSuperseded) {
				return fmt.Errorf("github: could not verify the cohort is still current; nothing was written, retry: %w", err)
			}
			// Superseded by a configuration edit alone: the same CI evidence
			// would be admitted again, so the check run says so and what
			// brings the review back, instead of being left as it was. The
			// verdict itself is still not published under the old one.
			// Not when the caller named a report link: that closure would
			// drop the link and answer success, and a delivery would be
			// recorded for a report never published. It is refused below
			// instead, and a retry without the link closes the run.
			namedLink := c.DetailsURL != "" && !c.DetailsURLOptional
			if errors.Is(err, errCohortConfigChanged) && (c.Outcome != channelkinds.TriggerOutcomeCouldNotFinish || !namedLink) {
				log.FromContext(ctx).Info("github: closing a workflow cohort's check run superseded by a configuration change; asks for a CI rerun",
					"repository", s.repo.String(), "pullRequest", s.number, "cohort", s.cohort, "outcome", string(c.Outcome), "err", err.Error())
				return s.closeConfigChanged(ctx, token, sha, existing, c.Outcome, err)
			}
			// A verdict is published only for a cohort that is still current.
			// A superseded claim may still be closed, as could_not_finish and
			// without a link, so it does not show "in progress" for ever. A
			// link the framework filled in on its own is dropped for that
			// closure; one the caller named is refused, so no delivery is
			// recorded for a link that was never published.
			if c.Outcome == channelkinds.TriggerOutcomeCouldNotFinish && c.DetailsURLOptional {
				c.DetailsURL = ""
			}
			if c.Outcome != channelkinds.TriggerOutcomeCouldNotFinish {
				return fmt.Errorf("github: cohort no longer current: %w", err)
			}
			if c.DetailsURL != "" {
				return fmt.Errorf("github: cohort no longer current, so the named report link cannot be published on it; nothing was written, conclude could_not_finish without the link to close the check run: %w", err)
			}
			log.FromContext(ctx).Info("github: closing a superseded workflow cohort's check run as could_not_finish, without a report",
				"repository", s.repo.String(), "pullRequest", s.number, "cohort", s.cohort, "err", err.Error())
		}
	}
	if c.Outcome == channelkinds.TriggerOutcomeCouldNotFinish && existing != nil && existing.Completed() &&
		blocksRequiredCheck(existing.Conclusion) {
		return fmt.Errorf("github: check run on %s#%d not changed: %w", s.repo, s.number, keptAnswer(existing))
	}
	write := checkruns.Write{
		Status:      "completed",
		Conclusion:  conclusion,
		DetailsURL:  c.DetailsURL,
		CompletedAt: time.Now().UTC().Format(time.RFC3339),
		// The commit this answer is about, recorded by the kind. A later round
		// reads it back to diff against what was already reviewed — a fact the
		// agent used to have to carry and restate.
		ExternalID: s.externalID(sha),
		Output: &checkruns.Output{
			Title:   titleFor(c.Outcome),
			Summary: boundSummary(c.Summary),
		},
	}
	if existing != nil {
		if err := s.api.Update(ctx, token, s.repo, existing.ID, write); err != nil {
			return fmt.Errorf("github: conclude check run on %s#%d: %w", s.repo, s.number, err)
		}
		return nil
	}
	write.Name = s.name
	write.HeadSHA = sha
	if _, err := s.api.Create(ctx, token, s.repo, write); err != nil {
		return fmt.Errorf("github: record check run on %s#%d: %w", s.repo, s.number, err)
	}
	return nil
}

// configChangedTitle and configChangedSummary are what a cohort's check run
// says when an edit to its input Channel or AgentClass superseded it.
const (
	configChangedTitle   = "Configuration changed: rerun CI to review"
	configChangedSummary = "The review of this commit was started under an input Channel or AgentClass configuration that has since changed, " +
		"so its result was not published. Re-run the workflows (or push a new commit) to start a review under the current configuration."
)

// closeConfigChanged closes a cohort's check run superseded by a
// configuration edit as action_required, so a required check stays blocked
// until a review under the current configuration runs. A completed result
// that already blocks (findings from this cohort) is kept rather than
// replaced. It answers nil only when the caller was closing the run anyway
// (could_not_finish); a verdict it did not publish is reported as an error.
func (s *checkRunSurface) closeConfigChanged(ctx context.Context, token, sha string, existing *checkruns.Run, outcome channelkinds.TriggerOutcome, cause error) error {
	if existing != nil && existing.Completed() && blocksRequiredCheck(existing.Conclusion) {
		// The same answer the ordinary path gives, so a caller closing the
		// run out (the operator) reads it as answered and stops retrying.
		return fmt.Errorf("github: check run on %s#%d not changed after a configuration change: %w", s.repo, s.number, keptAnswer(existing))
	}
	write := checkruns.Write{
		Status:      "completed",
		Conclusion:  "action_required",
		CompletedAt: time.Now().UTC().Format(time.RFC3339),
		ExternalID:  s.externalID(sha),
		Output:      &checkruns.Output{Title: configChangedTitle, Summary: configChangedSummary},
	}
	var err error
	if existing != nil {
		err = s.api.Update(ctx, token, s.repo, existing.ID, write)
	} else {
		write.Name, write.HeadSHA = s.name, sha
		_, err = s.api.Create(ctx, token, s.repo, write)
	}
	if err != nil {
		return fmt.Errorf("github: close check run on %s#%d after a configuration change: %w", s.repo, s.number, err)
	}
	if outcome == channelkinds.TriggerOutcomeCouldNotFinish {
		return nil
	}
	return fmt.Errorf("github: cohort no longer current, so the %s result was not published; the check run on %s#%d now asks for a CI rerun: %w", outcome, s.repo, s.number, cause)
}

// locate mints a token and resolves this binding's check-run identity, for
// Claim, Defer and an untargeted Conclude. Cohort bindings always use their
// authenticated revision and cohort, even after a new push or rerun. Pull
// request bindings resolve the current head, and since the head moves whenever
// someone pushes, Claim reports the commit it found and a targeted Conclude
// goes back to exactly that one (locateAt).
func (s *checkRunSurface) locate(ctx context.Context) (token, sha string, existing *checkruns.Run, err error) {
	return s.locateAt(ctx, "")
}

// locateAt is locate for a commit the caller already holds — a Claim's Target —
// or, given "", for the pull request's current head.
//
// The commit is checked against git's object-id shape before it reaches a URL:
// it came back from this kind's own Claim, but it has since lived in session
// state, and a value that is not a commit id has no business in an API path.
func (s *checkRunSurface) locateAt(ctx context.Context, target string) (token, sha string, existing *checkruns.Run, err error) {
	if target != "" && !commitIDPattern.MatchString(target) {
		return "", "", nil, fmt.Errorf("github: %q is not a commit id, so it cannot name a check run on %s#%d", target, s.repo, s.number)
	}
	minted, err := s.minter.Mint(ctx, githubapp.MintRequest{
		AppID:          s.appID,
		PrivateKeyPEM:  s.privateKey,
		InstallationID: s.installationID,
	})
	if err != nil {
		return "", "", nil, fmt.Errorf("github: mint installation token for %s: %w", s.repo, err)
	}
	// UnderlyingValue as late as possible, and into a local that never leaves
	// this call: SensitiveValue exists so a stray %v or a marshalled struct
	// redacts, and unwrapping it early would give that up for the whole surface.
	token = string(minted.AccessToken.UnderlyingValue())

	switch {
	case s.cohort != "":
		// A cohort's commit is fixed by its binding, so it is already the
		// commit any Claim on this surface reported; a Target adds nothing.
		sha = s.revision
		existing, err = s.api.FindByIdentity(ctx, token, s.repo, sha, s.name, cohortExternalID(s.cohort))
	default:
		sha = target
		if sha == "" {
			sha, err = s.api.PullRequestHeadSHA(ctx, token, s.repo, s.number)
			if err != nil {
				return "", "", nil, fmt.Errorf("github: read head commit of %s#%d: %w", s.repo, s.number, err)
			}
		}
		existing, err = s.api.FindByName(ctx, token, s.repo, sha, s.name, isCohortExternalID)
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("github: read check runs on %s#%d: %w", s.repo, s.number, err)
	}
	return token, sha, existing, nil
}

// ref renders a check run id for a human reading a tool result or a log.
//
// checkRunIDPattern below is its INVERSE and the two are pinned together by a
// round-trip test; a reword here that the pattern cannot read back is a
// silent loss of the one provider-minted value a replay has to be told.
func (s *checkRunSurface) ref(id int64) string {
	return fmt.Sprintf("%s%s%s%s%s#%d", s.name, checkRunRefInfix, strconv.FormatInt(id, 10), checkRunRefOn, s.repo, s.number)
}

// The two fixed spans of ref's rendering, named so the pattern that reads them
// back is built from the same strings rather than from a second spelling.
const (
	checkRunRefInfix = " check run "
	checkRunRefOn    = " on "
)

// headCommitLabel prefixes the head commit in the prompt renderPrompt composes.
// Read back by TriggerProviderStateIn; see ref's note on why the pair is one
// fact.
const headCommitLabel = "Head commit: "

// checkRunIDPattern reads back the id out of what ref wrote.
//
// Anchored on BOTH fixed spans rather than on the digits alone, because a
// transcript is full of numbers and a bare `\d+` would file a pull request
// number, a line count or a byte total as a mint — and a mint recorded that
// never happened shifts every later id in the sequence by a position, which is
// strictly worse than missing one.
var checkRunIDPattern = regexp.MustCompile(
	regexp.QuoteMeta(checkRunRefInfix) + `(\d+)` + regexp.QuoteMeta(checkRunRefOn))

// headCommitPattern reads back the head commit out of what renderPrompt wrote.
//
// The hex body is bounded to git's own object-id shape (40 for SHA-1, 64 for
// SHA-256) so the label alone cannot capture a sentence: a prompt that grew a
// line reading "Head commit: unknown" yields nothing here rather than seeding a
// stand-in with a word.
var headCommitPattern = regexp.MustCompile(
	regexp.QuoteMeta(headCommitLabel) + `(` + commitIDShape + `)\b`)

// commitIDShape is git's object-id shape: 40 hex for SHA-1, 64 for SHA-256.
const commitIDShape = `[0-9a-f]{40}|[0-9a-f]{64}`

// commitIDPattern matches a whole string that is a commit id.
var commitIDPattern = regexp.MustCompile(`^(?:` + commitIDShape + `)$`)

// TriggerProviderStateIn implements channelkinds.TriggerStatusReporter.
//
// It reads text THIS KIND wrote — the prompt its receiver rendered for the
// delivery, and the ref its own surface reports — and returns the two values in
// it that came from GitHub rather than from us: the head commit the surface
// resolved off the pull request, and the ids GitHub minted for the check runs
// it opened.
//
// Deliberately NOT a JSON decode of any tool's result. The values are embedded
// in prose the kind composed, and the tool that carries them today is not the
// only place they can land — a notice, a log line and a summary render the same
// ref. Matching the kind's own rendering finds them wherever it appears, and
// keeps this from becoming a rule about one tool's result schema.
func (Kind) TriggerProviderStateIn(text string) channelkinds.TriggerProviderState {
	var out channelkinds.TriggerProviderState
	if m := headCommitPattern.FindStringSubmatch(text); m != nil {
		out.SurfaceRevision = m[1]
	}
	for _, m := range checkRunIDPattern.FindAllStringSubmatch(text, -1) {
		out.MintedIDs = append(out.MintedIDs, m[1])
	}
	return out
}

// conclusionFor maps the framework's outcome vocabulary onto github's.
//
// This mapping is the whole reason the framework has its own words. `neutral`
// for could_not_finish rather than `failure` is deliberate: a review that could
// not run is not a statement that the change is bad, and a red X would be read
// as one by every maintainer who saw it.
func conclusionFor(o channelkinds.TriggerOutcome) (string, error) {
	switch o {
	case channelkinds.TriggerOutcomeClean:
		return "success", nil
	case channelkinds.TriggerOutcomeProblemsFound:
		return "action_required", nil
	case channelkinds.TriggerOutcomeCouldNotFinish:
		return "neutral", nil
	default:
		// Re-derives the refusal from the shared parser so this kind cannot
		// disagree with the seam about what the legal outcomes are.
		if _, err := channelkinds.ParseTriggerOutcome(string(o)); err != nil {
			return "", fmt.Errorf("github: cannot conclude a check run: %w", err)
		}
		return "", fmt.Errorf("github: cannot conclude a check run: outcome %q has no github conclusion", o)
	}
}

// outcomeFromConclusion reads a github conclusion back into the framework's
// vocabulary, for reporting an answer this kind (or a previous version of it)
// already wrote.
//
// Anything outside the three this kind writes — a run a maintainer cancelled,
// a `timed_out`, a `failure` from an older build — reads as could_not_finish.
// That is the honest reading: the commit carries an answer, and the answer is
// not "reviewed clean".
func outcomeFromConclusion(conclusion string) channelkinds.TriggerOutcome {
	switch conclusion {
	case "success":
		return channelkinds.TriggerOutcomeClean
	case "action_required":
		return channelkinds.TriggerOutcomeProblemsFound
	default:
		return channelkinds.TriggerOutcomeCouldNotFinish
	}
}

// blockingClosureTitles are the titles of the runs written action_required
// only to keep a required check blocked, with no review behind them.
var blockingClosureTitles = []string{configChangedTitle, draftClosedTitle, noticeNotStartedTitle}

// outcomeOf reads a completed run this kind wrote back into the framework's
// vocabulary. Two closures are written action_required only so they keep a
// required check blocked, not because anything was found: a cohort superseded
// by a configuration change, a draft that waited too long, and a waiting
// notice whose pull request changed (blockingClosureTitles). They are told
// apart from findings by their title and read as could_not_finish, so neither
// the agent nor the completion record is told findings stand that no review
// produced.
func outcomeOf(run *checkruns.Run) channelkinds.TriggerOutcome {
	if run.Conclusion == "action_required" && slices.Contains(blockingClosureTitles, run.Title) {
		return channelkinds.TriggerOutcomeCouldNotFinish
	}
	return outcomeFromConclusion(run.Conclusion)
}

// keptAnswer is the refusal for overwriting a completed run whose conclusion
// blocks a required check.
func keptAnswer(existing *checkruns.Run) *channelkinds.TriggerAnswerKeptError {
	kept := &channelkinds.TriggerAnswerKeptError{Kept: outcomeOf(existing)}
	// A blocking result that is not findings reads back as could_not_finish,
	// which alone would not say why it was protected.
	if kept.Kept != channelkinds.TriggerOutcomeProblemsFound {
		kept.Detail = fmt.Sprintf("a blocking `%s` conclusion", existing.Conclusion)
	}
	return kept
}

// blocksRequiredCheck reports whether a completed check run with this
// conclusion holds a required status check closed. GitHub lets a required
// check pass on `success`, `neutral` and `skipped` and on nothing else, so
// everything else blocks — including conclusions this kind never writes: a
// `failure` from an older build, a `timed_out`, a run a maintainer cancelled.
// Listing the passing ones is the fail-closed direction: a conclusion GitHub
// adds later is treated as blocking until someone decides otherwise.
func blocksRequiredCheck(conclusion string) bool {
	switch conclusion {
	case "success", "neutral", "skipped":
		return false
	default:
		return true
	}
}

// titleFor is the one-line heading github shows above the summary. Derived from
// the outcome rather than taken from the caller: the heading is the part a
// maintainer reads at a glance in a list of checks, and it must say what the
// check concluded, not what the agent chose to call it.
func titleFor(o channelkinds.TriggerOutcome) string {
	switch o {
	case channelkinds.TriggerOutcomeClean:
		return "No blocking findings"
	case channelkinds.TriggerOutcomeProblemsFound:
		return "Findings need attention"
	default:
		return "Could not complete"
	}
}

// validDetailsURL refuses a link this kind will not publish.
//
// The details URL is rendered as a clickable link under the operator's own App,
// to maintainers who chose to trust the App and not the agent. Only http(s)
// gets through, and only an absolute URL with a host — a scheme-relative or
// relative value would resolve against github.com and point a reader somewhere
// they would reasonably read as github's own.
func validDetailsURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("github: details URL is not a URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("github: details URL must be an absolute http(s) URL; %q is not", raw)
	}
	return nil
}

// maxSummaryRunes bounds the agent-authored summary published on the pull
// request.
//
// GitHub's own ceiling for a check run's output.summary is 65535 characters and
// it REJECTS an over-long body rather than trimming it — so an unbounded
// summary does not merely flood a pull request, it turns a finished review into
// a check run that never concludes, which is the exact failure this seam exists
// to end. Measured in runes so a cut cannot land mid-rune.
const maxSummaryRunes = 60000

// summaryTruncationMarker replaces what was cut. Visible on purpose: a reader
// puzzling over a summary that stops mid-sentence should be told that the
// prompt, not the review, is where it ended.
const summaryTruncationMarker = "\n\n_[…truncated to %d of %d characters]_"

// boundSummary caps the published summary, marking the cut.
func boundSummary(s string) string {
	n := utf8.RuneCountInString(s)
	if n <= maxSummaryRunes {
		return s
	}
	return string([]rune(s)[:maxSummaryRunes]) + fmt.Sprintf(summaryTruncationMarker, maxSummaryRunes, n)
}

// cohortExternalIDPrefix marks a check run as belonging to a workflow cohort.
//
// Install refuses to point one GitHub App at two Channels (an App has one
// webhook URL), but one commit can still carry both kinds of run under the
// App's slug: a Channel whose trigger was switched between pull requests and
// finished workflows, or an App moved to a new Channel, leaves its earlier
// runs on the commits it already reported on. The name alone cannot say whose
// a run is; the external id can. A pull-request run's is empty until it concludes and the
// commit it answers for afterwards; a cohort run's carries this prefix from
// the moment it is created. A bare digest would not do: a cohort is 64 hex
// characters, and so is a commit in a SHA-256 repository.
const cohortExternalIDPrefix = "workflow-cohort:"

// cohortExternalID is the external id a cohort's check run carries.
func cohortExternalID(cohort string) string { return cohortExternalIDPrefix + cohort }

// isCohortExternalID reports whether a check run's external id marks it as
// some workflow cohort's. It is what the pull-request path hands the lookup as
// "not mine"; the cohort path needs no such test, because it finds its run by
// the exact id and so can only ever reach its own.
func isCohortExternalID(externalID string) bool {
	return strings.HasPrefix(externalID, cohortExternalIDPrefix)
}

// claimExternalID is the external id a newly claimed run is created with:
// the cohort marker for a cohort binding, nothing for a pull request's, which
// records its commit only when it concludes.
func (s *checkRunSurface) claimExternalID() string {
	if s.cohort == "" {
		return ""
	}
	return cohortExternalID(s.cohort)
}

// externalID is what a concluded run records as its external id: the cohort
// marker for a cohort binding, so its own lookup finds this run again, and
// otherwise the commit the answer is about.
func (s *checkRunSurface) externalID(sha string) string {
	if s.cohort != "" {
		return cohortExternalID(s.cohort)
	}
	return sha
}
