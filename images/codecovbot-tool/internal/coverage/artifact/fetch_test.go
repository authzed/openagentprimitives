package artifact

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func archive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for n, v := range files {
		f, err := w.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestFetchValidatesProviderAndExtracts(t *testing.T) {
	metadata := `{"schema_version":"v1","repository":"owner/unit","run_id":17,"run_attempt":2,"head_sha":"abc","profile":"coverage.out","source":"source"}`
	zipData := archive(t, map[string]string{"metadata.json": metadata, "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
	var leaked bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/unit/actions/runs/17/attempts/2":
			fmt.Fprint(w, `{"id":17,"run_attempt":2,"head_sha":"abc","status":"completed","conclusion":"success","repository":{"full_name":"owner/unit"}}`)
		case "/repos/owner/unit/actions/runs/17/artifacts":
			fmt.Fprint(w, `{"total_count":1,"artifacts":[{"id":19,"name":"coverage-report","expired":false,"workflow_run":{"id":17,"head_sha":"abc"}}]}`)
		case "/repos/owner/unit/actions/artifacts/19/zip":
			http.Redirect(w, r, "/download", http.StatusFound)
		case "/download":
			leaked = r.Header.Get("Authorization") != ""
			_, _ = w.Write(zipData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "fetched")
	got, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: out, ExpectedSHA: "abc", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if leaked {
		t.Fatal("API token forwarded to download redirect")
	}
	if got.ArtifactID != 19 || got.Output != out {
		t.Fatalf("%+v", got)
	}
	b, err := os.ReadFile(filepath.Join(out, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
}
func TestArchiveSafety(t *testing.T) {
	for _, name := range []string{"../escape", "/absolute", "source/../../escape", "source\\escape", "C:/escape"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			if err := extract(archive(t, map[string]string{name: "bad"}), dir); err == nil {
				t.Fatal("unsafe archive accepted")
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatal("partial output remains")
			}
		})
	}
}
func TestRejectUntrustedRedirect(t *testing.T) {
	if allowedDownload("https://attacker.invalid/archive", "") {
		t.Fatal("untrusted download permitted")
	}
	if allowedDownload("http://api.github.com/archive", "") {
		t.Fatal("HTTP permitted")
	}
	if !allowedDownload("https://production.blob.core.windows.net/archive", "") {
		t.Fatal("provider signed download denied")
	}
	if allowedDownload("https://blob.core.windows.net.attacker.invalid/archive", "") {
		t.Fatal("suffix spoof permitted")
	}
}

func TestDuplicateAndSymlinkArchiveRejected(t *testing.T) {
	for _, kind := range []string{"duplicate", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			var b bytes.Buffer
			w := zip.NewWriter(&b)
			if kind == "duplicate" {
				for i := 0; i < 2; i++ {
					f, err := w.Create("same")
					if err != nil {
						t.Fatal(err)
					}
					if _, err = f.Write([]byte("value")); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				h := &zip.FileHeader{Name: "link"}
				h.SetMode(os.ModeSymlink | 0777)
				f, err := w.CreateHeader(h)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.Write([]byte("../escape")); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := inspect(b.Bytes()); err == nil {
				t.Fatal("unsafe zip accepted")
			}
		})
	}
}

// A measured module ships its whole source tree, so an archive with thousands
// of small files and directories must still be accepted.
func TestArchiveAcceptsManySmallEntries(t *testing.T) {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for d := 0; d < 100; d++ {
		if _, err := w.Create(fmt.Sprintf("source/pkg%d/", d)); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 40; i++ {
			f, err := w.Create(fmt.Sprintf("source/pkg%d/file%d.go", d, i))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write([]byte("package p\n")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "out")
	if err := extract(b.Bytes(), dir); err != nil {
		t.Fatalf("archive with 4100 entries rejected: %v", err)
	}
}
func TestArchiveLimitsAndExistingOutput(t *testing.T) {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for i := 0; i <= MaxEntries; i++ {
		if _, err := w.Create(fmt.Sprintf("item%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(b.Bytes()); err == nil {
		t.Fatal("entry cap ignored")
	}
	dir := t.TempDir()
	if err := extract(archive(t, map[string]string{"ok": "value"}), dir); err == nil {
		t.Fatal("existing output overwritten")
	}
}
func TestRejectCaseAliasingArchive(t *testing.T) {
	data := archive(t, map[string]string{"metadata.json": "verified", "Metadata.json": "different"})
	if _, err := inspect(data); err == nil {
		t.Fatal("case-aliasing names can overwrite verified metadata on case-insensitive filesystems")
	}
}
func TestRejectFailedProducerBeforeArtifactDownload(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/repos/owner/unit/actions/runs/17/attempts/2" {
			t.Error("must refuse failed producer before listing or downloading artifacts")
		}
		fmt.Fprint(w, `{"id":17,"run_attempt":2,"head_sha":"abc","status":"completed","conclusion":"failure","repository":{"full_name":"owner/unit"}}`)
	}))
	defer srv.Close()
	_, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: filepath.Join(t.TempDir(), "out"), Token: "secret"})
	if err == nil {
		t.Fatal("failed producer must be unavailable")
	}
	if calls != 1 {
		t.Fatalf("made %d provider calls for failed producer", calls)
	}
}
func TestFetchKeepsPRHeadSeparateFromProviderMerge(t *testing.T) {
	data := archive(t, map[string]string{"metadata.json": `{"schema_version":"v1","repository":"owner/unit","run_id":17,"run_attempt":2,"head_sha":"source","tested_sha":"merge","base_sha":"base","profile":"coverage.out","source":"source"}`, "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/unit/actions/runs/17/attempts/2":
			fmt.Fprint(w, `{"id":17,"run_attempt":2,"head_sha":"merge","status":"completed","conclusion":"success","repository":{"full_name":"owner/unit"},"pull_requests":[{"number":7,"head":{"sha":"source"},"base":{"sha":"base"}}]}`)
		case "/repos/owner/unit/actions/runs/17/artifacts":
			fmt.Fprint(w, `{"total_count":1,"artifacts":[{"id":19,"name":"coverage-report","workflow_run":{"id":17,"head_sha":"merge"}}]}`)
		case "/repos/owner/unit/actions/artifacts/19/zip":
			_, err := w.Write(data)
			if err != nil {
				t.Error(err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	result, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: filepath.Join(t.TempDir(), "out"), ExpectedSHA: "source", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if result.HeadSHA != "source" || result.Metadata.TestedSHA != "merge" {
		t.Fatalf("conflated source and merge: %+v", result)
	}
}
func TestFetchVerifiesDistinctCheckoutMergeParents(t *testing.T) {
	mergeSHA := "cccccccccccccccccccccccccccccccccccccccc"
	metadataJSON := fmt.Sprintf(`{"schema_version":"v1","repository":"owner/unit","run_id":17,"run_attempt":2,"head_sha":"source","tested_sha":%q,"base_sha":"base","profile":"coverage.out","source":"source"}`, mergeSHA)
	data := archive(t, map[string]string{"metadata.json": metadataJSON, "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
	checked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/unit/actions/runs/17/attempts/2":
			fmt.Fprint(w, `{"id":17,"run_attempt":2,"head_sha":"source","status":"completed","conclusion":"success","repository":{"full_name":"owner/unit"},"pull_requests":[{"number":7,"head":{"sha":"source"},"base":{"sha":"base"}}]}`)
		case "/repos/owner/unit/actions/runs/17/artifacts":
			fmt.Fprint(w, `{"total_count":1,"artifacts":[{"id":19,"name":"coverage-report","workflow_run":{"id":17,"head_sha":"source"}}]}`)
		case "/repos/owner/unit/actions/artifacts/19/zip":
			if _, err := w.Write(data); err != nil {
				t.Error(err)
			}
		case "/repos/owner/unit/commits/" + mergeSHA:
			t.Error("merge parents must come from the git commits endpoint, which omits file patches")
			http.NotFound(w, r)
		case "/repos/owner/unit/git/commits/" + mergeSHA:
			checked = true
			fmt.Fprintf(w, `{"sha":%q,"parents":[{"sha":"base"},{"sha":"source"}]}`, mergeSHA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	_, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: filepath.Join(t.TempDir(), "out"), ExpectedSHA: "source", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("artifact checkout SHA differing from run SHA was trusted without authenticated merge-parent evidence")
	}
}

// CI can test a merge onto a base other than the API's base.sha: the base
// branch moved before the merge ref was computed, or the PR is stacked on
// another PR's generated merge. The merge's first parent is the tested base,
// accepted only when it is on the PR's base branch (directly, or as the
// second parent of a stacked merge).
func TestFetchAuthenticatesMergeTestedBase(t *testing.T) {
	const (
		mergeSHA    = "cccccccccccccccccccccccccccccccccccccccc"
		apiBase     = "1111111111111111111111111111111111111111"
		newerBase   = "2222222222222222222222222222222222222222"
		stackedBase = "3333333333333333333333333333333333333333"
		lowerHead   = "4444444444444444444444444444444444444444"
		unrelated   = "5555555555555555555555555555555555555555"
		baseRef     = "feature/lower"
	)
	cases := []struct {
		name     string
		parent   string            // the merge's first parent
		recorded string            // metadata base_sha
		compare  map[string]string // first SHA of compare SHA...baseRef -> status
		parents  map[string]string // a base commit's parents, as JSON
		wantErr  string
	}{
		{name: "newer base on the base branch: accepted", parent: newerBase, recorded: newerBase, compare: map[string]string{newerBase: "ahead"}},
		{name: "tested base is the base branch tip: accepted", parent: newerBase, recorded: newerBase, compare: map[string]string{newerBase: "identical"}},
		{name: "stacked on a generated merge of the lower PR: accepted", parent: stackedBase, recorded: stackedBase,
			compare: map[string]string{stackedBase: "diverged", lowerHead: "identical"},
			parents: map[string]string{stackedBase: fmt.Sprintf(`[{"sha":%q},{"sha":%q}]`, apiBase, lowerHead)}},
		{name: "first parent unrelated to the base branch: refused", parent: unrelated, recorded: unrelated,
			compare: map[string]string{unrelated: "diverged"},
			parents: map[string]string{unrelated: fmt.Sprintf(`[{"sha":%q}]`, apiBase)}, wantErr: "neither the PR's base nor on its base branch"},
		{name: "stacked merge whose second parent is off the base branch: refused", parent: stackedBase, recorded: stackedBase,
			compare: map[string]string{stackedBase: "diverged", lowerHead: "behind"},
			parents: map[string]string{stackedBase: fmt.Sprintf(`[{"sha":%q},{"sha":%q}]`, apiBase, lowerHead)}, wantErr: "neither the PR's base nor on its base branch"},
		{name: "recorded base is the API base but CI merged onto another: refused", parent: newerBase, recorded: apiBase,
			compare: map[string]string{newerBase: "ahead"}, wantErr: "recorded base"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			metadataJSON := fmt.Sprintf(`{"schema_version":"v1","repository":"owner/unit","run_id":17,"run_attempt":2,"head_sha":"source","tested_sha":%q,"base_sha":%q,"profile":"coverage.out","source":"source"}`, mergeSHA, tc.recorded)
			data := archive(t, map[string]string{"metadata.json": metadataJSON, "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/repos/owner/unit/actions/runs/17/attempts/2":
					fmt.Fprintf(w, `{"id":17,"run_attempt":2,"head_sha":"source","status":"completed","conclusion":"success","repository":{"full_name":"owner/unit"},"pull_requests":[{"number":7,"head":{"sha":"source"},"base":{"sha":%q,"ref":%q}}]}`, apiBase, baseRef)
				case r.URL.Path == "/repos/owner/unit/actions/runs/17/artifacts":
					fmt.Fprint(w, `{"total_count":1,"artifacts":[{"id":19,"name":"coverage-report","workflow_run":{"id":17,"head_sha":"source"}}]}`)
				case r.URL.Path == "/repos/owner/unit/actions/artifacts/19/zip":
					if _, err := w.Write(data); err != nil {
						t.Error(err)
					}
				case r.URL.Path == "/repos/owner/unit/git/commits/"+mergeSHA:
					fmt.Fprintf(w, `{"sha":%q,"parents":[{"sha":%q},{"sha":"source"}]}`, mergeSHA, tc.parent)
				case strings.HasPrefix(r.URL.Path, "/repos/owner/unit/git/commits/"):
					sha := strings.TrimPrefix(r.URL.Path, "/repos/owner/unit/git/commits/")
					parents, ok := tc.parents[sha]
					if !ok {
						http.NotFound(w, r)
						return
					}
					fmt.Fprintf(w, `{"sha":%q,"parents":%s}`, sha, parents)
				case strings.HasPrefix(r.URL.Path, "/repos/owner/unit/compare/"):
					if r.URL.Query().Get("per_page") != "1" || r.URL.Query().Get("page") != "2" {
						t.Errorf("compare must skip the patch-bearing first page, got %q", r.URL.RawQuery)
					}
					from, ref, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/owner/unit/compare/"), "...")
					status, known := tc.compare[from]
					if !ok || ref != baseRef || !known {
						t.Errorf("unexpected compare %s", r.URL.Path)
						http.NotFound(w, r)
						return
					}
					fmt.Fprintf(w, `{"status":%q}`, status)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			got, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: filepath.Join(t.TempDir(), "out"), ExpectedSHA: "source", Token: "secret"})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Metadata.BaseSHA != tc.parent {
				t.Fatalf("tested base = %q, want merge's first parent %q", got.Metadata.BaseSHA, tc.parent)
			}
		})
	}
}

// A re-run leaves the earlier attempt's same-named artifact in the run's
// listing; the one whose metadata names the requested attempt is chosen.
func TestFetchSelectsArtifactForRequestedAttempt(t *testing.T) {
	meta := func(attempt int) string {
		return fmt.Sprintf(`{"schema_version":"v1","repository":"owner/unit","run_id":17,"run_attempt":%d,"head_sha":"abc","profile":"coverage.out","source":"source"}`, attempt)
	}
	first := archive(t, map[string]string{"metadata.json": meta(1), "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
	second := archive(t, map[string]string{"metadata.json": meta(2), "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		switch r.URL.Path {
		case "/repos/owner/unit/actions/runs/17/attempts/2":
			fmt.Fprint(w, `{"id":17,"run_attempt":2,"head_sha":"abc","status":"completed","conclusion":"success","repository":{"full_name":"owner/unit"}}`)
		case "/repos/owner/unit/actions/runs/17/artifacts":
			fmt.Fprint(w, `{"total_count":2,"artifacts":[{"id":18,"name":"coverage-report","workflow_run":{"id":17,"head_sha":"abc"}},{"id":19,"name":"coverage-report","workflow_run":{"id":17,"head_sha":"abc"}}]}`)
		case "/repos/owner/unit/actions/artifacts/18/zip":
			_, err = w.Write(first)
		case "/repos/owner/unit/actions/artifacts/19/zip":
			_, err = w.Write(second)
		default:
			http.NotFound(w, r)
		}
		if err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	got, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: filepath.Join(t.TempDir(), "out"), ExpectedSHA: "abc", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ArtifactID != 19 || got.Metadata.RunAttempt != 2 {
		t.Fatalf("selected the wrong attempt's artifact: %+v", got)
	}
}

// GitHub leaves a fork pull request's workflow run without pull_requests, so a
// synthetic merge checkout has no authenticated base to verify against. Fork
// pull requests are unsupported, and the refusal says so.
func TestFetchRefusesForkMergeCheckoutWithReason(t *testing.T) {
	mergeSHA := "cccccccccccccccccccccccccccccccccccccccc"
	metadataJSON := fmt.Sprintf(`{"schema_version":"v1","repository":"owner/unit","run_id":17,"run_attempt":2,"head_sha":"source","tested_sha":%q,"base_sha":"base","profile":"coverage.out","source":"source"}`, mergeSHA)
	data := archive(t, map[string]string{"metadata.json": metadataJSON, "coverage.out": "mode: set\n", "source/go.mod": "module synthetic.test/unit\n"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/unit/actions/runs/17/attempts/2":
			fmt.Fprint(w, `{"id":17,"run_attempt":2,"head_sha":"source","status":"completed","conclusion":"success","repository":{"full_name":"owner/unit"},"pull_requests":[]}`)
		case "/repos/owner/unit/actions/runs/17/artifacts":
			fmt.Fprint(w, `{"total_count":1,"artifacts":[{"id":19,"name":"coverage-report","workflow_run":{"id":17,"head_sha":"source"}}]}`)
		case "/repos/owner/unit/actions/artifacts/19/zip":
			if _, err := w.Write(data); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	_, err := (Fetcher{APIBaseURL: srv.URL, Client: srv.Client()}).Fetch(context.Background(), Options{Repository: "owner/unit", RunID: 17, Attempt: 2, ArtifactName: "coverage-report", Output: filepath.Join(t.TempDir(), "out"), ExpectedSHA: "source", Token: "secret"})
	if err == nil || !strings.Contains(err.Error(), "fork") {
		t.Fatalf("fork merge checkout must be refused naming the reason, got %v", err)
	}
}
