// Package checkruns is the installation-scoped half of this kind's GitHub REST
// surface: reading a pull request's head commit, and reading and writing the
// check runs on it.
//
// Separate from appprovision, which authenticates as the APP (a JWT signed with
// the App's private key) to read and repoint the App's own configuration. These
// calls authenticate as an INSTALLATION (a minted access token) because they
// act on a repository, and the two legs have different credentials, different
// lifetimes and different blast radii. Keeping them in different packages is
// what stops a future call from reaching for whichever token is nearest.
//
// Nothing here decides WHAT to write. The mapping from the framework's outcome
// vocabulary onto github's conclusions, the refusal of an unpublishable
// argument, and the find-or-create ordering all live in the kind
// (../triggerstatus.go); this package is the wire.
package checkruns

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// defaultBaseURL is GitHub's API host. Overridden by WithBaseURL for a test's
// stand-in server or a self-hosted instance.
const defaultBaseURL = "https://api.github.com"

// defaultTimeout bounds one call. A check-run write happening at the end of a
// review must not be the thing that hangs a session.
const defaultTimeout = 30 * time.Second

// maxResponseBodyBytes bounds how much of a response this client reads, so a
// misbehaving or malicious server cannot force unbounded memory growth. The
// list endpoint is the largest of these and is already page-bounded below.
const maxResponseBodyBytes = 1 << 20 // 1 MiB

// apiVersion pins the REST schema this package decodes. GitHub dates its
// breaking changes; naming the version is what keeps a future default from
// silently changing the shapes below.
const apiVersion = "2022-11-28"

// Repo names a repository as GitHub addresses it.
type Repo struct {
	Owner string
	Name  string
}

func (r Repo) String() string { return r.Owner + "/" + r.Name }

// Client talks to the installation-scoped REST API.
type Client struct {
	baseURL string
	http    *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client at a stand-in GitHub.
func WithBaseURL(u string) Option {
	return func(c *Client) {
		if u != "" {
			c.baseURL = u
		}
	}
}

// New returns a client for the real GitHub API unless told otherwise.
func New(opts ...Option) *Client {
	c := &Client{baseURL: defaultBaseURL, http: &http.Client{Timeout: defaultTimeout}}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Run is one check run, reduced to what a caller needs to decide whether the
// commit already carries an answer and which run to write to.
type Run struct {
	ID int64
	// Status is github's lifecycle value: "queued", "in_progress" or
	// "completed".
	Status string
	// Conclusion is set only on a completed run.
	Conclusion string
	// Title is the run's output title, which tells apart two answers written
	// with the same conclusion (a verdict, and a closure that only blocks).
	Title string
}

// Completed reports whether this run already carries an answer.
func (r Run) Completed() bool { return r.Status == "completed" && r.Conclusion != "" }

// Write is the body of a check-run create or update. One shape for both: the
// fields github accepts are the same, and a second struct would be two places
// for a field to be spelled.
type Write struct {
	// Name and HeadSHA are set on a CREATE only; github derives both for an
	// update from the run being patched.
	Name    string `json:"name,omitempty"`
	HeadSHA string `json:"head_sha,omitempty"`

	Status     string `json:"status,omitempty"`
	Conclusion string `json:"conclusion,omitempty"`
	DetailsURL string `json:"details_url,omitempty"`
	// ExternalID is the caller's own correlation handle. This kind records the
	// commit the answer is about, so a later round can diff against it.
	ExternalID string `json:"external_id,omitempty"`

	StartedAt   string  `json:"started_at,omitempty"`
	CompletedAt string  `json:"completed_at,omitempty"`
	Output      *Output `json:"output,omitempty"`
}

// Output is the rendered body a person reads on the pull request.
type Output struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

// PullRequestHeadSHA reads the commit a pull request currently points at.
//
// Read LIVE rather than carried from the webhook that started the session on
// purpose: one session spans a pull request's whole life, so a SHA frozen at
// session creation is wrong from the second push onward — and a caller with no
// session at all (an operator closing a claim nobody finished) has no frozen
// value to carry in the first place.
func (c *Client) PullRequestHeadSHA(ctx context.Context, token string, repo Repo, number int) (string, error) {
	path := "/repos/" + repo.String() + "/pulls/" + strconv.Itoa(number)
	var resp struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := c.do(ctx, http.MethodGet, path, token, nil, &resp); err != nil {
		return "", err
	}
	if resp.Head.SHA == "" {
		return "", fmt.Errorf("github %s: response carried no head commit", path)
	}
	return resp.Head.SHA, nil
}

// findByNameMaxPages bounds FindByName's read of one commit's same-named runs.
// A commit collects one such run per caller that shares the name, plus one per
// rerun of whatever those callers answer for; a thousand is far past any real
// commit and is where the read gives up rather than guess.
const findByNameMaxPages = 10

// FindByName returns the caller's own check run named name on commit sha, or
// (nil, nil) when there is none.
//
// "Own" is the caller's to define: foreign reports, from a run's external id,
// that the run belongs to someone else filing under the same name, and such a
// run is never returned — not adopted, not concluded, not read as an answer. A
// nil foreign owns every run of that name.
//
// Filtered server-side by check_name so a busy commit's other checks are never
// read at all, and read with filter=all: the API's default returns only the
// LATEST run of a name, which is the wrong one whenever a foreign run was
// filed after the caller's. Of the runs left, the most recently created wins
// (ids only grow), which is the one the default filter used to hand back when
// every run of the name was the caller's.
func (c *Client) FindByName(ctx context.Context, token string, repo Repo, sha, name string, foreign func(externalID string) bool) (*Run, error) {
	path := "/repos/" + repo.String() + "/commits/" + sha + "/check-runs"
	var found *Run
	for page := 1; page <= findByNameMaxPages; page++ {
		var resp struct {
			Runs []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				ExternalID string `json:"external_id"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				Output     struct {
					Title string `json:"title"`
				} `json:"output"`
			} `json:"check_runs"`
		}
		// Escaped rather than concatenated raw: the name comes from a CRD field, so
		// it is operator-authored and not attacker-chosen, but a query parameter
		// assembled by hand is how a filter silently stops filtering.
		query := "?check_name=" + url.QueryEscape(name) + "&filter=all&per_page=100&page=" + strconv.Itoa(page)
		if err := c.do(ctx, http.MethodGet, path+query, token, nil, &resp); err != nil {
			return nil, err
		}
		for _, r := range resp.Runs {
			// check_name is a server-side filter, but it is re-checked here: a
			// stand-in server, or a future API that loosens the filter to a
			// prefix match, would otherwise let this kind write to a run it does
			// not own.
			if r.Name != name {
				continue
			}
			if foreign != nil && foreign(r.ExternalID) {
				continue
			}
			if found == nil || r.ID > found.ID {
				found = &Run{ID: r.ID, Status: r.Status, Conclusion: r.Conclusion, Title: r.Output.Title}
			}
		}
		if len(resp.Runs) < 100 {
			return found, nil
		}
	}
	return nil, fmt.Errorf("github %s: more than %d pages of check runs named %q on one commit; refusing to pick one", path, findByNameMaxPages, name)
}

// QueuedByName lists the QUEUED runs named name on commit sha whose external id
// mine accepts. It is how a caller finds notices it left on a commit without
// knowing exactly which one (a commit superseded by a newer push), so it reads
// every page, the same bounded way FindByName does.
func (c *Client) QueuedByName(ctx context.Context, token string, repo Repo, sha, name string, mine func(externalID string) bool) ([]Run, error) {
	path := "/repos/" + repo.String() + "/commits/" + sha + "/check-runs"
	var queued []Run
	for page := 1; page <= findByNameMaxPages; page++ {
		var resp struct {
			Runs []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				ExternalID string `json:"external_id"`
				Status     string `json:"status"`
			} `json:"check_runs"`
		}
		query := "?check_name=" + url.QueryEscape(name) + "&filter=all&per_page=100&page=" + strconv.Itoa(page)
		if err := c.do(ctx, http.MethodGet, path+query, token, nil, &resp); err != nil {
			return nil, err
		}
		for _, r := range resp.Runs {
			if r.Name == name && r.Status == "queued" && r.ID > 0 && mine(r.ExternalID) {
				queued = append(queued, Run{ID: r.ID, Status: r.Status})
			}
		}
		if len(resp.Runs) < 100 {
			return queued, nil
		}
	}
	return nil, fmt.Errorf("github %s: more than %d pages of check runs named %q on one commit", path, findByNameMaxPages, name)
}

// FindByIdentity finds one immutable CI-cohort run, including earlier runs at
// the same SHA. A same-name run belonging to another cohort is never reused.
func (c *Client) FindByIdentity(ctx context.Context, token string, repo Repo, sha, name, externalID string) (*Run, error) {
	if sha == "" || name == "" || externalID == "" {
		return nil, fmt.Errorf("check-run identity needs revision, name and external ID")
	}
	var found *Run
	for page := 1; page <= 10; page++ {
		endpoint := "/repos/" + repo.String() + "/commits/" + sha + "/check-runs?check_name=" + url.QueryEscape(name) + "&filter=all&per_page=100&page=" + strconv.Itoa(page)
		var response struct {
			Total int `json:"total_count"`
			Runs  []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				HeadSHA    string `json:"head_sha"`
				ExternalID string `json:"external_id"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				Output     struct {
					Title string `json:"title"`
				} `json:"output"`
			} `json:"check_runs"`
		}
		if err := c.do(ctx, http.MethodGet, endpoint, token, nil, &response); err != nil {
			return nil, err
		}
		if response.Total > 1000 {
			return nil, fmt.Errorf("check-run lookup exceeds bounded page limit")
		}
		for _, r := range response.Runs {
			if r.Name != name || r.ExternalID != externalID {
				continue
			}
			if r.ID <= 0 || (r.HeadSHA != "" && r.HeadSHA != sha) {
				return nil, fmt.Errorf("check-run provider identity mismatch")
			}
			if found != nil {
				return nil, fmt.Errorf("ambiguous check runs for CI cohort")
			}
			found = &Run{ID: r.ID, Status: r.Status, Conclusion: r.Conclusion, Title: r.Output.Title}
		}
		if page*100 >= response.Total {
			return found, nil
		}
	}
	return nil, fmt.Errorf("check-run lookup exceeds bounded page limit")
}

// Create opens a new check run and returns it.
func (c *Client) Create(ctx context.Context, token string, repo Repo, w Write) (*Run, error) {
	path := "/repos/" + repo.String() + "/check-runs"
	var resp struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, path, token, w, &resp); err != nil {
		return nil, err
	}
	return &Run{ID: resp.ID, Status: w.Status, Conclusion: w.Conclusion}, nil
}

// Update patches an existing check run.
func (c *Client) Update(ctx context.Context, token string, repo Repo, id int64, w Write) error {
	path := "/repos/" + repo.String() + "/check-runs/" + strconv.FormatInt(id, 10)
	return c.do(ctx, http.MethodPatch, path, token, w, nil)
}

// do performs one call. body is JSON-encoded when non-nil; out is decoded into
// when non-nil.
//
// The token never appears in a returned error. Neither does a response body: a
// provider error page can embed request context, and these errors travel back
// to a model as a tool result.
func (c *Client) do(ctx context.Context, method, path, token string, body, out any) error {
	var buf io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("github %s: encode request: %w", path, err)
		}
		buf = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, buf)
	if err != nil {
		return fmt.Errorf("github %s: build request failed", path)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.http.Do(req)
	if err != nil {
		// The error is not wrapped: *url.Error's message embeds the full URL,
		// and a caller logging it would spread the repository path into places
		// that only asked whether the call worked.
		return fmt.Errorf("github %s: call failed", path)
	}
	defer func() { _ = res.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBodyBytes))
	if err != nil {
		return fmt.Errorf("github %s: read response: %w", path, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("github %s: status %d", path, res.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("github %s: decode response: %w", path, err)
	}
	return nil
}
