package github

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds"
	"github.com/authzed/openagentprimitives/pkg/channels/channelkinds/github/checkruns"
	"github.com/authzed/openagentprimitives/pkg/platform/identity/credkind/githubapp"
)

type workflowPR struct {
	Number int `json:"number"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
	} `json:"base"`
}
type workflowRun struct {
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	PullRequests []workflowPR `json:"pull_requests"`

	ID         int64  `json:"id"`
	RunAttempt int    `json:"run_attempt"`
	HeadSHA    string `json:"head_sha"`
	// HeadBranch and HeadRepository name where the tested commit lives. They
	// are read ONLY off the authenticated run, never off a delivery, and only
	// to find the pull request a run arrived without (findPullRequest).
	HeadBranch     string `json:"head_branch"`
	HeadRepository struct {
		FullName string `json:"full_name"`
		Owner    struct {
			Login string `json:"login"`
		} `json:"owner"`
	} `json:"head_repository"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	// UpdatedAt is when the provider last changed the run; for a completed
	// run, about when it finished. Read only off the authenticated run, to
	// bound how long a draft pull request's review may wait, and cleared from
	// every run recorded in a cohort snapshot so the cohort's identity never
	// depends on it.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}
type workflowEvent struct {
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Action     string `json:"action"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Run workflowRun `json:"workflow_run"`
}
type workflowProvider interface {
	Run(context.Context, string, int64, int) (workflowRun, error)
	// Pulls lists the pull requests of repo associated with commit sha.
	Pulls(context.Context, string, string) ([]prEvent, error)
	// PullsByHead lists repo's open pull requests whose head is the branch
	// named "owner:branch".
	PullsByHead(context.Context, string, string) ([]prEvent, error)
	Runs(context.Context, string, string, string) ([]workflowRun, error)
}

func (receiver) RequiresAdmission(ch *api.Channel, event string) bool {
	return ch.Spec.GitHub != nil && ch.Spec.GitHub.Trigger != nil && event == "workflow_run"
}

// selectedWorkflows returns the workflow paths a Channel selects for repo.
// GitHub repository names are case-insensitive, and install validates a
// typed name through GitHub's API, which accepts any case, then stores it as
// typed; so a delivery's name is matched without regard to case. An exact
// match wins, so a configuration naming one repository twice in different
// cases still reads deterministically.
func selectedWorkflows(cfg *api.GitHubTriggerConfig, repo string) []string {
	if cfg == nil {
		return nil
	}
	if paths, ok := cfg.Workflows[repo]; ok {
		return paths
	}
	// Compared lowercased rather than with strings.EqualFold, which this
	// package's signature guard bans outright to keep the MAC comparison
	// constant time. Repository names are ASCII, so the two agree here.
	want := strings.ToLower(repo)
	for _, key := range slices.Sorted(maps.Keys(cfg.Workflows)) {
		if strings.ToLower(key) == want {
			return cfg.Workflows[key]
		}
	}
	return nil
}

func translateWorkflow(ctx context.Context, ch *api.Channel, r channelkinds.WebhookRequest) (*channelkinds.WebhookInbound, error) {
	if r.Headers.Get("X-GitHub-Event") != "workflow_run" {
		return nil, nil
	}
	var ev workflowEvent
	if err := json.Unmarshal(r.Body, &ev); err != nil {
		return nil, fmt.Errorf("github workflow delivery: %w", err)
	}
	if ev.Action != "completed" {
		return nil, nil
	}
	if ev.Run.ID <= 0 || ev.Run.RunAttempt <= 0 || ev.Run.HeadSHA == "" || ev.Repository.FullName == "" {
		return nil, fmt.Errorf("github workflow delivery is missing run identity")
	}
	paths := selectedWorkflows(ch.Spec.GitHub.Trigger, ev.Repository.FullName)
	if len(paths) == 0 {
		// Verified, and from a repository the App is installed on, but not
		// one this Channel selects: worth a line, because a misspelled
		// repository otherwise looks exactly like a quiet one.
		log.FromContext(ctx).Info("github: workflow_run delivery names a repository this Channel does not select; ignored",
			"namespace", ch.Namespace, "channel", ch.Name, "repository", ev.Repository.FullName, "runID", ev.Run.ID)
		return nil, nil
	}
	workflowPath, pathErr := normalizeWorkflowPath(ev.Run.Path)
	if pathErr != nil {
		return nil, pathErr
	}
	if !slices.Contains(paths, workflowPath) {
		return nil, nil
	}
	return &channelkinds.WebhookInbound{Event: "workflow_run", ChannelKey: fmt.Sprintf("workflow:%s@%s", ev.Repository.FullName, ev.Run.HeadSHA), AuthzSubject: ch.Spec.AuthzSubject}, nil
}
func (receiverInstance receiver) AdmitWebhook(ctx context.Context, ch *api.Channel, secrets channelkinds.WebhookSecrets, event string, body []byte, providerAPIBaseURL string) (channelkinds.WebhookAdmission, error) {
	if event != "workflow_run" {
		return channelkinds.WebhookAdmission{Done: true, Reason: "event no longer configured"}, nil
	}
	var delivery workflowEvent
	if err := json.Unmarshal(body, &delivery); err != nil {
		return channelkinds.WebhookAdmission{}, fmt.Errorf("workflow delivery: %w", err)
	}
	installation, parseErr := strconv.ParseInt(string(secrets.Data["installation-id"]), 10, 64)
	if parseErr != nil || installation <= 0 || delivery.Installation.ID != installation {
		return channelkinds.WebhookAdmission{}, fmt.Errorf("workflow delivery installation does not match bound credentials")
	}
	minted, err := githubapp.NewHTTPMinter(githubapp.WithBaseURL(minterBaseURL(providerAPIBaseURL))).Mint(ctx, githubapp.MintRequest{AppID: string(secrets.Data["app-id"]), InstallationID: string(secrets.Data["installation-id"]), PrivateKeyPEM: secrets.Data["private-key"]})
	if err != nil {
		return channelkinds.WebhookAdmission{}, fmt.Errorf("workflow readiness token: %w", err)
	}
	classIdentity, err := loadWorkflowClassIdentity(ctx, receiverInstance.k8sClient, ch)
	if err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	token := string(minted.AccessToken.UnderlyingValue())
	admission, checks, err := admitWorkflowWithChecks(ctx, ch, body, &httpWorkflowProvider{token: token, baseURL: minterBaseURL(providerAPIBaseURL), client: &http.Client{Timeout: 30 * time.Second}}, classIdentity)
	if err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	// Written before the admission is reported, and a failure fails the
	// attempt: the queue retries it, so a notice or a closure the pull request
	// is owed is never silently skipped.
	if err := applyCohortChecks(ctx, checkruns.New(checkruns.WithBaseURL(minterBaseURL(providerAPIBaseURL))), token, delivery.Repository.FullName, checkRunName(ch), checks); err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	return admission, nil
}

// draftWait is how long a draft pull request's finished CI waits to be marked
// ready for review before its review is given up, counted from when the
// triggering run finished. Well inside the admission queue's retention.
const draftWait = 7 * 24 * time.Hour

// workflowNow is admission's clock; a test replaces it.
var workflowNow = time.Now

// cohortCheck is one write admission owes a pull request's checks: a queued
// notice that a cohort is waiting, or the closure of one that will never
// start. Admission returns them as data rather than writing them, so
// revalidation — which re-runs admission to compare — never writes at all.
type cohortCheck struct {
	SHA string
	// Cohort names the one cohort run this is about. Empty only for a
	// closure of every queued cohort notice on SHA (a superseded commit).
	Cohort string
	// Queue leaves a queued notice when the cohort has no run yet; otherwise
	// the run is completed with Conclusion.
	Queue      bool
	Conclusion string
	Title      string
	Summary    string
}

// applyCohortChecks performs admission's check-run writes for repo.
func applyCohortChecks(ctx context.Context, client *checkruns.Client, token, repo, name string, checks []cohortCheck) error {
	if len(checks) == 0 {
		return nil
	}
	owner, repoName, ok := strings.Cut(repo, "/")
	if !ok {
		return fmt.Errorf("github: repository %q is not owner/name", repo)
	}
	target := checkruns.Repo{Owner: owner, Name: repoName}
	for _, c := range checks {
		output := &checkruns.Output{Title: c.Title, Summary: boundSummary(c.Summary)}
		if c.Cohort == "" {
			queued, err := client.QueuedByName(ctx, token, target, c.SHA, name, isCohortExternalID)
			if err != nil {
				return fmt.Errorf("github: read queued cohort check runs on %s@%s: %w", repo, c.SHA, err)
			}
			for _, run := range queued {
				if err := client.Update(ctx, token, target, run.ID, checkruns.Write{Status: "completed", Conclusion: c.Conclusion, CompletedAt: workflowNow().UTC().Format(time.RFC3339), Output: output}); err != nil {
					return fmt.Errorf("github: close superseded check run %d on %s: %w", run.ID, repo, err)
				}
			}
			continue
		}
		existing, err := client.FindByIdentity(ctx, token, target, c.SHA, name, cohortExternalID(c.Cohort))
		if err != nil {
			return fmt.Errorf("github: read cohort check run on %s@%s: %w", repo, c.SHA, err)
		}
		if c.Queue {
			// Left alone if the cohort already has a run: a notice never
			// overwrites a review in progress or an answer.
			if existing != nil {
				continue
			}
			// A notice an earlier cohort left on this commit (a CI rerun or
			// a configuration edit during the hold changed the cohort) is
			// moved over to this one rather than a second notice created
			// beside it. Not closed: on the current head a completed run
			// would read as an answer, and a neutral one passes a required
			// check.
			queued, err := client.QueuedByName(ctx, token, target, c.SHA, name, isCohortExternalID)
			if err != nil {
				return fmt.Errorf("github: read queued cohort check runs on %s@%s: %w", repo, c.SHA, err)
			}
			if len(queued) > 0 {
				newest := slices.MaxFunc(queued, func(a, b checkruns.Run) int { return cmp.Compare(a.ID, b.ID) })
				if err := client.Update(ctx, token, target, newest.ID, checkruns.Write{ExternalID: cohortExternalID(c.Cohort), Output: output}); err != nil {
					return fmt.Errorf("github: move waiting notice %d on %s@%s to its current cohort: %w", newest.ID, repo, c.SHA, err)
				}
				continue
			}
			if _, err := client.Create(ctx, token, target, checkruns.Write{Name: name, HeadSHA: c.SHA, Status: "queued", ExternalID: cohortExternalID(c.Cohort), Output: output}); err != nil {
				return fmt.Errorf("github: leave a waiting notice on %s@%s: %w", repo, c.SHA, err)
			}
			continue
		}
		if existing != nil && existing.Completed() {
			continue
		}
		write := checkruns.Write{Status: "completed", Conclusion: c.Conclusion, CompletedAt: workflowNow().UTC().Format(time.RFC3339), ExternalID: cohortExternalID(c.Cohort), Output: output}
		if existing != nil {
			err = client.Update(ctx, token, target, existing.ID, write)
		} else {
			write.Name, write.HeadSHA = name, c.SHA
			_, err = client.Create(ctx, token, target, write)
		}
		if err != nil {
			return fmt.Errorf("github: close cohort check run on %s@%s: %w", repo, c.SHA, err)
		}
	}
	return nil
}

// admitWorkflow is admission without its check-run writes: what revalidation
// and most tests need.
func admitWorkflow(ctx context.Context, ch *api.Channel, body []byte, provider workflowProvider, classIdentities ...workflowClassIdentity) (channelkinds.WebhookAdmission, error) {
	admission, _, err := admitWorkflowWithChecks(ctx, ch, body, provider, classIdentities...)
	return admission, err
}

func admitWorkflowWithChecks(ctx context.Context, ch *api.Channel, body []byte, provider workflowProvider, classIdentities ...workflowClassIdentity) (channelkinds.WebhookAdmission, []cohortCheck, error) {
	var checks []cohortCheck
	admission, err := admitWorkflowInto(ctx, ch, body, provider, &checks, classIdentities...)
	if err != nil {
		return channelkinds.WebhookAdmission{}, nil, err
	}
	return admission, checks, nil
}

func admitWorkflowInto(ctx context.Context, ch *api.Channel, body []byte, provider workflowProvider, checks *[]cohortCheck, classIdentities ...workflowClassIdentity) (channelkinds.WebhookAdmission, error) {
	var ev workflowEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	cfg := ch.Spec.GitHub
	if cfg == nil || cfg.Trigger == nil {
		return channelkinds.WebhookAdmission{Done: true, Reason: "trigger removed"}, nil
	}
	paths := slices.Clone(selectedWorkflows(cfg.Trigger, ev.Repository.FullName))
	sort.Strings(paths)
	eventPath, pathErr := normalizeWorkflowPath(ev.Run.Path)
	if ev.Action != "completed" || ev.Run.ID <= 0 || ev.Run.RunAttempt <= 0 || ev.Run.HeadSHA == "" || pathErr != nil || len(paths) == 0 || !slices.Contains(paths, eventPath) {
		return channelkinds.WebhookAdmission{Done: true, Reason: "invalid or no longer selected workflow event"}, nil
	}
	authenticated, err := provider.Run(ctx, ev.Repository.FullName, ev.Run.ID, ev.Run.RunAttempt)
	if err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	authenticatedPath, pathErr := normalizeWorkflowPath(authenticated.Path)
	if pathErr != nil || authenticated.ID != ev.Run.ID || authenticated.RunAttempt != ev.Run.RunAttempt || authenticated.HeadSHA != ev.Run.HeadSHA || authenticatedPath != eventPath || authenticated.Event != "pull_request" || authenticated.Status != "completed" || authenticated.Conclusion == "" || authenticated.Repository.FullName != ev.Repository.FullName {
		return channelkinds.WebhookAdmission{Done: true, Reason: "workflow event does not match authenticated run attempt"}, nil
	}
	// The run names its pull request, or it does not: GitHub leaves
	// pull_requests empty for a run whose head is on a fork, which is the
	// ordinary shape of a fork pull request's CI. Such a run is matched to a
	// pull request by looking it up (findPullRequest); without one there is
	// nothing to report on, and the run is complete, so waiting would only
	// ask the same question again. It is finished, with the reason recorded.
	var association workflowPR
	var prs []prEvent
	lookedUp := false
	switch len(authenticated.PullRequests) {
	case 0:
		found, why, err := findPullRequest(ctx, provider, ev.Repository.FullName, authenticated)
		if err != nil {
			return channelkinds.WebhookAdmission{}, err
		}
		if found == nil {
			reason := fmt.Sprintf("workflow run %d in %s names no pull request and none was found for its head commit %s: %s",
				authenticated.ID, ev.Repository.FullName, authenticated.HeadSHA, why)
			logr.FromContextOrDiscard(ctx).Info("github: workflow run admission rejected; no pull request to report on",
				"repository", ev.Repository.FullName, "runID", authenticated.ID, "runAttempt", authenticated.RunAttempt, "reason", reason)
			// A fork pull request that got a push, or was closed, while its
			// draft waited: the notice on this commit will never be picked up.
			*checks = append(*checks, noticeNotStarted(authenticated.HeadSHA))
			return channelkinds.WebhookAdmission{Done: true, Reason: reason}, nil
		}
		association.Number = found.Number
		association.Head.SHA = found.PullRequest.Head.SHA
		association.Base.SHA = found.PullRequest.Base.SHA
		prs, lookedUp = []prEvent{*found}, true
	case 1:
		association = authenticated.PullRequests[0]
	default:
		return channelkinds.WebhookAdmission{Done: true, Reason: "run has ambiguous pull-request association"}, nil
	}
	if association.Number <= 0 || association.Head.SHA == "" || association.Base.SHA == "" {
		return channelkinds.WebhookAdmission{Done: true, Reason: "run has incomplete pull-request revision association"}, nil
	}
	// GitHub reports a run's pull_requests[].head.sha as the pull request's
	// CURRENT head, not the commit the run tested. A run that tested an older
	// commit (a push landed while it ran, or cancel-in-progress cancelled it)
	// would otherwise be filed under the newer head and its verdict published
	// on code CI never ran against. Only a run of the current head counts; the
	// newer head's own runs start their own admission.
	if association.Head.SHA != authenticated.HeadSHA {
		reason := fmt.Sprintf("superseded: run tested %s, pull request head is now %s", authenticated.HeadSHA, association.Head.SHA)
		logr.FromContextOrDiscard(ctx).Info("github: workflow run admission rejected; run did not test the pull request's current head",
			"repository", ev.Repository.FullName, "runID", authenticated.ID, "runAttempt", authenticated.RunAttempt, "pullRequest", association.Number, "reason", reason)
		// A waiting notice this commit was left (its pull request was a draft)
		// will never be picked up now; it is closed rather than left queued.
		*checks = append(*checks, cohortCheck{SHA: authenticated.HeadSHA, Conclusion: "neutral",
			Title:   "Superseded by a newer push",
			Summary: fmt.Sprintf("This commit is no longer the head of pull request #%d (now %s), so its review will not start here. The newer commit's CI starts its own.", association.Number, association.Head.SHA)})
		return channelkinds.WebhookAdmission{Done: true, Reason: reason}, nil
	}
	if !lookedUp {
		var err error
		prs, err = provider.Pulls(ctx, ev.Repository.FullName, authenticated.HeadSHA)
		if err != nil {
			return channelkinds.WebhookAdmission{}, err
		}
		if len(prs) == 0 {
			return channelkinds.WebhookAdmission{Reason: "waiting for provider pull-request association"}, nil
		}
	}
	var current []prEvent
	for _, pr := range prs {
		// GitHub returns head.repo as null once a fork is deleted, which would
		// decode as a same-repository pull request and clear the fork gate.
		// Without a head repository there is no evidence it is not a fork, so
		// it is treated as one.
		if pr.PullRequest.Head.Repo.FullName == "" {
			pr.PullRequest.Head.Repo.Fork = true
		}
		if pr.Number != association.Number || pr.PullRequest.State != "open" || pr.PullRequest.Head.SHA != association.Head.SHA || pr.PullRequest.Base.SHA != association.Base.SHA {
			continue
		}
		// A fork pull request that is not eligible is NOT filtered here, for
		// the reason Translate gives on the pull-request path: declining an
		// interesting pull request is different from ignoring an uninteresting
		// delivery. Its session starts, renderPrompt tells the agent it is
		// ineligible in the same words, TriggerFacts gates on the same answer,
		// and the agent declines on the check run where the author can see why.
		current = append(current, pr)
	}
	if len(current) != 1 {
		// The pull request was closed, or its head or base moved, while a
		// draft waited: close the notice this commit was left.
		*checks = append(*checks, noticeNotStarted(authenticated.HeadSHA))
		return channelkinds.WebhookAdmission{Done: true, Reason: "no unambiguous current PR for tested revision/base"}, nil
	}
	var selected []workflowRun
	// finished is when the newest run in the cohort finished, which is what a
	// draft's wait is counted from: a rerun during the hold restarts it, so an
	// older attempt's delivery does not close the newer cohort's notice early.
	var finished time.Time
	if authenticated.UpdatedAt != nil {
		finished = *authenticated.UpdatedAt
	}
	for _, path := range paths {
		runs, err := provider.Runs(ctx, ev.Repository.FullName, path, authenticated.HeadSHA)
		if err != nil {
			return channelkinds.WebhookAdmission{}, err
		}
		var latest, unknown workflowRun
		for _, run := range runs {
			runPath, pathErr := normalizeWorkflowPath(run.Path)
			if pathErr != nil || runPath != path || run.Event != "pull_request" || run.ID <= 0 || run.RunAttempt <= 0 || run.HeadSHA != authenticated.HeadSHA {
				return channelkinds.WebhookAdmission{}, fmt.Errorf("invalid provider evidence for selected workflow %s", path)
			}
			// A run of a looked-up pull request names no pull request either,
			// for the same reason the delivered run did not; it is filed under
			// that pull request because it tested the same commit, which the
			// listing already filtered on.
			if lookedUp && len(run.PullRequests) == 0 {
				if run.ID > latest.ID || (run.ID == latest.ID && run.RunAttempt > latest.RunAttempt) {
					latest = run
				}
				continue
			}
			if len(run.PullRequests) != 1 || run.PullRequests[0].Number <= 0 || run.PullRequests[0].Head.SHA == "" || run.PullRequests[0].Base.SHA == "" {
				if run.ID > unknown.ID || (run.ID == unknown.ID && run.RunAttempt > unknown.RunAttempt) {
					unknown = run
				}
				continue
			}
			if run.PullRequests[0] != association {
				continue
			}
			if run.ID > latest.ID || (run.ID == latest.ID && run.RunAttempt > latest.RunAttempt) {
				latest = run
			}
		}
		// Unknown applicability of a newer run cannot establish that an old
		// success is still the latest prerequisite. Keep its durable trigger.
		if unknown.ID > 0 && (unknown.ID > latest.ID || (unknown.ID == latest.ID && unknown.RunAttempt >= latest.RunAttempt)) {
			return channelkinds.WebhookAdmission{Reason: "waiting for latest run PR association: " + path}, nil
		}
		if latest.ID == 0 || latest.Status != "completed" || latest.Conclusion == "" {
			return channelkinds.WebhookAdmission{Reason: "waiting for " + path}, nil
		}
		latest.Path = path
		if latest.UpdatedAt != nil && latest.UpdatedAt.After(finished) {
			finished = *latest.UpdatedAt
		}
		// Kept out of the snapshot: it is not part of the cohort's identity.
		latest.UpdatedAt = nil
		selected = append(selected, latest)
	}
	// Bind the complete workflow set, source revision, and all latest attempts.
	var classIdentity workflowClassIdentity
	if len(classIdentities) > 0 {
		classIdentity = classIdentities[0]
	}
	snapshot, err := json.Marshal(workflowSnapshot{ChannelUID: string(ch.UID), ChannelGeneration: ch.Generation, AgentClass: classIdentity, Repository: ev.Repository.FullName, PR: association.Number, HeadSHA: association.Head.SHA, BaseSHA: association.Base.SHA, RunHeadSHA: authenticated.HeadSHA, Runs: selected})
	if err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	promptRuns, err := json.Marshal(workflowPromptRuns(selected))
	if err != nil {
		return channelkinds.WebhookAdmission{}, err
	}
	digest := sha256.Sum256(snapshot)
	cohort := hex.EncodeToString(digest[:])
	if draft := current[0]; draft.PullRequest.Draft && (cfg.SkipDrafts == nil || *cfg.SkipDrafts) {
		return holdDraft(ctx, ev.Repository.FullName, draft, authenticated, finished, cohort, checks), nil
	}
	result := channelkinds.WebhookAdmission{Done: true, Reason: "all selected workflows completed"}
	for _, pr := range current {
		if !reviewAllowed(pr) {
			// Recorded here as well as on the pull request: whoever inspects
			// the admission should not have to open GitHub to learn the
			// session it started was only ever going to decline.
			result.Reason = "all selected workflows completed; the pull request is from a fork whose author GitHub did not verify as an organization member, so its session declines it on the check run"
		}
		pr.Action = "workflow_completed"
		pr.Repository.FullName = ev.Repository.FullName
		contextBody, err := json.Marshal(pr)
		if err != nil {
			return channelkinds.WebhookAdmission{}, err
		}
		// Who owns the session and where it links back to are not set here:
		// the admission queue derives both from this context through the same
		// receiver capabilities every other webhook-started session uses.
		external := map[string]string{"trigger_revision": pr.PullRequest.Head.SHA, "trigger_cohort": cohort, "workflow_runs": string(snapshot), "trigger_agentclass_generation": strconv.FormatInt(classIdentity.Generation, 10)}
		// Repository-authored text remains inside renderPrompt's untrusted block.
		// The trusted part names only the runs' identity and result: branch
		// and repository names in the full snapshot are chosen by whoever
		// pushed, so they stay out of it.
		prompt := renderPrompt(pr, false) + "\n\nAll configured workflows are terminal. Provider-verified workflow runs (run IDs, attempts, conclusions):\n" + string(promptRuns) + "\nUse artifacts from these exact runs/attempts; never execute artifact content."
		result.Ready = append(result.Ready, channelkinds.AdmittedWebhook{ChannelKey: formatChannelKey(ev.Repository.FullName, pr.Number) + "@" + cohort, MessageText: prompt, ContextEvent: "pull_request", Context: contextBody, External: external})
	}
	return result, nil
}

// holdDraft is admission's answer for a draft pull request whose selected
// workflows have all finished: keep the delivery pending, recheck it on the
// queue's backoff, and say so on the pull request with a queued check run
// tagged with the cohort, which the review adopts once the pull request is
// marked ready (the cohort does not depend on draft state, so it is the same
// one). No subscription to ready_for_review is needed: the recheck finds it.
//
// Bounded by draftWait from finished, when the cohort's newest run finished.
// Past it the delivery is finished and the notice closed as action_required,
// which keeps a required check blocked and tells the author what restarts the
// review.
func holdDraft(ctx context.Context, repo string, draft prEvent, run workflowRun, finished time.Time, cohort string, checks *[]cohortCheck) channelkinds.WebhookAdmission {
	sha := draft.PullRequest.Head.SHA
	var deadline time.Time
	if !finished.IsZero() {
		deadline = finished.Add(draftWait)
	}
	if !deadline.IsZero() && !workflowNow().Before(deadline) {
		reason := fmt.Sprintf("pull request #%d stayed a draft for %s after its CI finished, so its review was not started", draft.Number, draftWait)
		logr.FromContextOrDiscard(ctx).Info("github: workflow admission finished; pull request stayed a draft past the wait limit",
			"repository", repo, "pullRequest", draft.Number, "runID", run.ID, "cohort", cohort)
		*checks = append(*checks, cohortCheck{SHA: sha, Cohort: cohort, Conclusion: "action_required",
			Title:   draftClosedTitle,
			Summary: fmt.Sprintf("CI finished for this commit, but the pull request stayed a draft for %s, so its review was not started. Mark it ready for review, then re-run the workflows (or push a new commit) to start one.", draftWait)})
		return channelkinds.WebhookAdmission{Done: true, Reason: reason}
	}
	*checks = append(*checks, cohortCheck{SHA: sha, Cohort: cohort, Queue: true,
		Title:   "Waiting for ready for review",
		Summary: fmt.Sprintf("CI finished for this commit, but the pull request is a draft. The review starts once it is marked ready for review (checked about every %s), for up to %s after CI finished.", maxDraftRecheck, draftWait)})
	result := channelkinds.WebhookAdmission{Reason: fmt.Sprintf("waiting for pull request #%d to be marked ready for review: it is a draft", draft.Number)}
	if !deadline.IsZero() {
		// An hour past the deadline, so the queue asks again after it and
		// this function, not the queue's give-up, is what finishes it.
		result.HoldUntil = deadline.Add(time.Hour)
	}
	return result
}

// draftClosedTitle is the title of a waiting notice closed because its pull
// request stayed a draft too long. Read back by the trigger surface, which
// must not take its action_required for findings.
const draftClosedTitle = "Review not started: still a draft"

// noticeNotStartedTitle is the title of a waiting notice closed because its
// commit is no longer the head of one open pull request.
const noticeNotStartedTitle = "Review not started: pull request changed"

// noticeNotStarted closes every queued cohort notice on sha when admission
// finds the commit no longer belongs to exactly one open pull request. It is
// action_required, not neutral: which of the reasons applies (a closed pull
// request, a push, a new base) is not known here, and on a commit that is
// still a head, or becomes one again when a pull request is reopened, neutral
// would pass a required check nobody reviewed.
func noticeNotStarted(sha string) cohortCheck {
	return cohortCheck{SHA: sha, Conclusion: "action_required", Title: noticeNotStartedTitle,
		Summary: "This commit is no longer the head of an open pull request, so the review it was waiting for will not start. If the pull request is open on this commit, re-run the workflows (or push a new commit) to start one."}
}

// maxDraftRecheck is the admission queue's longest retry spacing, which is how
// often a waiting draft is rechecked once its backoff has grown. Stated here
// only for the notice a person reads.
const maxDraftRecheck = 15 * time.Minute

// workflowPromptRun is what the trusted part of a session's prompt says about
// one selected run. It deliberately carries no branch or repository name.
type workflowPromptRun struct {
	ID         int64  `json:"id"`
	RunAttempt int    `json:"run_attempt"`
	Path       string `json:"path"`
	Conclusion string `json:"conclusion"`
}

func workflowPromptRuns(runs []workflowRun) []workflowPromptRun {
	out := make([]workflowPromptRun, 0, len(runs))
	for _, run := range runs {
		out = append(out, workflowPromptRun{ID: run.ID, RunAttempt: run.RunAttempt, Path: run.Path, Conclusion: run.Conclusion})
	}
	return out
}

// findPullRequest finds the pull request a completed workflow run tested when
// the run itself names none.
//
// Everything it asks with comes off the AUTHENTICATED run, never off the
// delivery: the head commit, and the head repository's owner and branch. It
// asks only about repo, the repository the run belongs to, which is one the
// Channel selected, so a fork's branch can only ever name a pull request INTO
// that repository and cannot widen what the session reaches.
//
// A match is accepted only when it is unambiguous: exactly one OPEN pull
// request in repo whose head commit is the run's head commit. Pull requests
// associated with the commit are asked for first; when there are none, the
// head branch is. Zero or several matches is no match, and why is returned
// for the record.
func findPullRequest(ctx context.Context, provider workflowProvider, repo string, run workflowRun) (*prEvent, string, error) {
	matching := func(prs []prEvent) []prEvent {
		var out []prEvent
		for _, pr := range prs {
			if pr.Number > 0 && pr.PullRequest.State == "open" && pr.PullRequest.Head.SHA == run.HeadSHA &&
				!slices.ContainsFunc(out, func(seen prEvent) bool { return seen.Number == pr.Number }) {
				pr.Repository.FullName = repo
				out = append(out, pr)
			}
		}
		return out
	}
	byCommit, err := provider.Pulls(ctx, repo, run.HeadSHA)
	if err != nil {
		return nil, "", err
	}
	found := matching(byCommit)
	if len(found) == 0 {
		owner, branch := run.HeadRepository.Owner.Login, run.HeadBranch
		if owner == "" || branch == "" {
			return nil, "the run names no head branch to look up", nil
		}
		byHead, err := provider.PullsByHead(ctx, repo, owner+":"+branch)
		if err != nil {
			return nil, "", err
		}
		found = matching(byHead)
	}
	switch len(found) {
	case 1:
		return &found[0], "", nil
	case 0:
		return nil, "no open pull request has that head commit", nil
	default:
		return nil, fmt.Sprintf("%d open pull requests have that head commit", len(found)), nil
	}
}

type httpWorkflowProvider struct {
	token, baseURL string
	client         *http.Client
}

func (p *httpWorkflowProvider) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := *p.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("github readiness request failed")
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	if len(raw) > 4<<20 {
		return fmt.Errorf("github readiness response exceeds limit")
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("github readiness HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, out)
}
func (p *httpWorkflowProvider) Pulls(ctx context.Context, repo, sha string) ([]prEvent, error) {
	var associated []struct {
		Number int `json:"number"`
	}
	if err := p.get(ctx, "/repos/"+repo+"/commits/"+url.PathEscape(sha)+"/pulls?per_page=100", &associated); err != nil {
		return nil, err
	}
	if len(associated) >= 100 {
		return nil, fmt.Errorf("too many associated pull requests to establish readiness")
	}
	return p.readPulls(ctx, repo, associated)
}

// readPulls reads each listed pull request of repo in full, from repo's own
// pulls endpoint, so whatever a listing returned, what is used is that
// repository's record of it.
func (p *httpWorkflowProvider) readPulls(ctx context.Context, repo string, listed []struct {
	Number int `json:"number"`
}) ([]prEvent, error) {
	var prs []prEvent
	for _, candidate := range listed {
		var pr prEvent
		pr.Number = candidate.Number
		pr.Repository.FullName = repo
		if err := p.get(ctx, fmt.Sprintf("/repos/%s/pulls/%d", repo, candidate.Number), &pr.PullRequest); err != nil {
			return nil, err
		}
		prs = append(prs, pr)
	}
	return prs, nil
}
func (p *httpWorkflowProvider) PullsByHead(ctx context.Context, repo, head string) ([]prEvent, error) {
	var listed []struct {
		Number int `json:"number"`
	}
	if err := p.get(ctx, "/repos/"+repo+"/pulls?state=open&per_page=100&head="+url.QueryEscape(head), &listed); err != nil {
		return nil, err
	}
	if len(listed) >= 100 {
		return nil, fmt.Errorf("too many pull requests for one head branch to establish readiness")
	}
	return p.readPulls(ctx, repo, listed)
}

func (p *httpWorkflowProvider) Runs(ctx context.Context, repo, path, sha string) ([]workflowRun, error) {
	var runs []workflowRun
	for page := 1; page <= 10; page++ {
		var result struct {
			Runs  []workflowRun `json:"workflow_runs"`
			Total int           `json:"total_count"`
		}
		endpoint := fmt.Sprintf("/repos/%s/actions/workflows/%s/runs?head_sha=%s&event=pull_request&per_page=100&page=%d", repo, url.PathEscape(strings.TrimPrefix(path, ".github/workflows/")), url.QueryEscape(sha), page)
		if err := p.get(ctx, endpoint, &result); err != nil {
			return nil, err
		}
		if result.Total < 0 || result.Total > 1000 {
			return nil, fmt.Errorf("workflow run listing exceeds bounded search results")
		}
		runs = append(runs, result.Runs...)
		if len(result.Runs) < 100 && result.Total > len(runs) {
			return nil, fmt.Errorf("workflow run listing is incomplete")
		}
		if len(result.Runs) < 100 {
			return runs, nil
		}
	}
	return nil, fmt.Errorf("workflow runs exceed bounded pagination")
}

var workflowRefPattern = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

func normalizeWorkflowPath(value string) (string, error) {
	name, ref, hasRef := strings.Cut(value, "@")
	if hasRef && (ref == "" || !workflowRefPattern.MatchString(ref) || strings.Contains(ref, "..")) {
		return "", fmt.Errorf("invalid workflow ref suffix")
	}
	if !strings.HasPrefix(name, ".github/workflows/") || path.Clean(name) != name || strings.Count(name, "/") != 2 || (!strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml")) {
		return "", fmt.Errorf("invalid workflow YAML path")
	}
	return name, nil
}
func (p *httpWorkflowProvider) Run(ctx context.Context, repo string, id int64, attempt int) (workflowRun, error) {
	var run workflowRun
	if id <= 0 || attempt <= 0 {
		return run, fmt.Errorf("invalid workflow run attempt")
	}
	err := p.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/attempts/%d", repo, id, attempt), &run)
	return run, err
}
