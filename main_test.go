package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testConfig(statePath string) Config {
	return Config{
		GitHubToken:       "test-token",
		GitHubOwner:       "demo",
		GitHubAPIBase:     "https://api.github.com",
		AllowedRepos:      map[string]bool{},
		IgnoreRepos:       map[string]bool{},
		PollInterval:      60 * time.Second,
		MaxReviewsPerPoll: 5,
		StatePath:         statePath,
		LLMAPIBase:        "https://api.example.com/v1",
		LLMAPIKey:         "test-key",
		LLMModelFast:      "fast-model",
		LLMModelDeep:      "deep-model",
		LLMDeepThreshold:  500,
		LLMMaxDiffChars:   5000,
		LLMTimeout:        10 * time.Second,
		UserAgent:         "pr-review-bot-test/1.0",
		SystemPrompt:      "sys",
	}
}

type fakeGitHub struct {
	repos    []string
	prs      map[string][]PR
	diffs    map[string]string
	comments []string
}

func (f *fakeGitHub) listRepos(context.Context, Config) ([]string, error) {
	return f.repos, nil
}
func (f *fakeGitHub) listOpenPRs(_ context.Context, repo string) ([]PR, error) {
	return f.prs[repo], nil
}
func (f *fakeGitHub) getPR(_ context.Context, repo string, number int) (PR, error) {
	for _, p := range f.prs[repo] {
		if p.Number == number {
			return p, nil
		}
	}
	return PR{}, errors.New("not found")
}
func (f *fakeGitHub) getPRDiff(_ context.Context, repo string, number int) (string, error) {
	return f.diffs[repo], nil
}
func (f *fakeGitHub) upsertPRComment(_ context.Context, _ string, _ int, body string) (string, error) {
	f.comments = append(f.comments, body)
	return "created", nil
}

func makePR(number int, sha, repo, headRepo string, draft bool) PR {
	pr := PR{Number: number, State: "open", Draft: draft, Title: "Test PR", Body: "desc"}
	pr.Head.SHA = sha
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{FullName: headRepo}
	pr.Base.Repo = &struct {
		FullName string `json:"full_name"`
	}{FullName: repo}
	return pr
}

func TestFilterDiff(t *testing.T) {
	raw := "diff --git a/web/package-lock.json b/web/package-lock.json\n+junk\n" +
		"diff --git a/web/dist/app.js b/web/dist/app.js\n+minified\n" +
		"diff --git a/assets/logo.png b/assets/logo.png\nBinary\n" +
		"diff --git a/cmd/app/main.go b/cmd/app/main.go\n+println(1)\n"
	kept, keptFiles, skipped := filterDiff(raw)
	if len(keptFiles) != 1 || keptFiles[0] != "cmd/app/main.go" {
		t.Fatalf("unexpected keptFiles: %v", keptFiles)
	}
	if len(skipped) != 3 {
		t.Fatalf("expected 3 skipped, got %v", skipped)
	}
	if !strings.Contains(kept, "println(1)") || strings.Contains(kept, "junk") {
		t.Fatalf("unexpected filtered diff: %q", kept)
	}
}

func TestIsReviewablePR(t *testing.T) {
	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.IgnoreRepos["demo/ignored"] = true

	if ok, r := isReviewablePR(cfg, "demo/app", makePR(1, "a", "demo/app", "demo/app", false)); !ok {
		t.Fatalf("expected reviewable, got %s", r)
	}
	if ok, r := isReviewablePR(cfg, "demo/app", makePR(2, "a", "demo/app", "evil/app", false)); ok || r != "fork_pr" {
		t.Fatalf("expected fork_pr block, got %v %s", ok, r)
	}
	if ok, r := isReviewablePR(cfg, "demo/app", makePR(3, "a", "demo/app", "demo/app", true)); ok || r != "draft" {
		t.Fatalf("expected draft block, got %v %s", ok, r)
	}
	if ok, r := isReviewablePR(cfg, "demo/ignored", makePR(4, "a", "demo/ignored", "demo/ignored", false)); ok || r != "ignored_repo" {
		t.Fatalf("expected ignored_repo block, got %v %s", ok, r)
	}
	if ok, r := isReviewablePR(cfg, "other/app", makePR(5, "a", "other/app", "other/app", false)); ok || r != "owner_mismatch" {
		t.Fatalf("expected owner_mismatch block, got %v %s", ok, r)
	}
}

func TestFirstBootSeedsBaselineAndDedupes(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	cfg := testConfig(statePath)
	gh := &fakeGitHub{
		repos: []string{"demo/app"},
		prs:   map[string][]PR{"demo/app": {makePR(1, "sha1111", "demo/app", "demo/app", false)}},
		diffs: map[string]string{"demo/app": "diff --git a/a.go b/a.go\n+x := 1\n"},
	}
	calls := 0
	llm := func(_ context.Context, _ Config, model, _ string) (string, error) {
		calls++
		if model != "fast-model" {
			t.Fatalf("expected fast-model, got %s", model)
		}
		return "未发现明显问题", nil
	}
	reviewed := map[string]string{}
	n, err := pollOnce(t.Context(), cfg, gh, reviewed, true, llm)
	if err != nil || n != 0 || calls != 0 || len(gh.comments) != 0 {
		t.Fatalf("seed boot failed: n=%d calls=%d comments=%d err=%v", n, calls, len(gh.comments), err)
	}
	if reviewed["demo/app#1"] != "sha1111" {
		t.Fatalf("expected baseline recorded, got %v", reviewed)
	}
	// Repeat poll on same SHA does nothing.
	n, err = pollOnce(t.Context(), cfg, gh, reviewed, false, llm)
	if err != nil || n != 0 || calls != 0 {
		t.Fatalf("dedupe failed: n=%d calls=%d err=%v", n, calls, err)
	}
	// Updated SHA triggers review once.
	gh.prs["demo/app"][0].Head.SHA = "sha2222"
	n, err = pollOnce(t.Context(), cfg, gh, reviewed, false, llm)
	if err != nil || n != 1 || calls != 1 || len(gh.comments) != 1 {
		t.Fatalf("update review failed: n=%d calls=%d comments=%d err=%v", n, calls, len(gh.comments), err)
	}
}

func TestFallbackAndStatePerms(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	cfg := testConfig(statePath)
	cfg.LLMModelFallback = "backup-model"
	gh := &fakeGitHub{
		repos: []string{"demo/app"},
		prs:   map[string][]PR{"demo/app": {makePR(2, "abc1234", "demo/app", "demo/app", false)}},
		diffs: map[string]string{"demo/app": "diff --git a/a.go b/a.go\n+ok\n"},
	}
	var seen []string
	used, err := reviewPR(t.Context(), cfg, gh, "demo/app", gh.prs["demo/app"][0], "", false, func(_ context.Context, _ Config, model, _ string) (string, error) {
		seen = append(seen, model)
		if model == "fast-model" {
			return "", errors.New("primary down")
		}
		return "备用通过", nil
	})
	if err != nil || used != "backup-model" || len(seen) != 2 {
		t.Fatalf("fallback failed: used=%s seen=%v err=%v", used, seen, err)
	}
	if err := saveState(statePath, map[string]string{"demo/app#2": "abc1234"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600, got %o", info.Mode().Perm())
	}
}

func TestCallOpenAICompatibleOmitsSamplingParamsAndSetsUA(t *testing.T) {
	var gotUA string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"未发现明显问题"}}]}`))
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.LLMAPIBase = srv.URL
	cfg.LLMSendSampling = false
	out, err := callOpenAICompatible(t.Context(), cfg, "fast-model", "diff")
	if err != nil || out != "未发现明显问题" {
		t.Fatalf("unexpected llm result: out=%q err=%v", out, err)
	}
	if gotUA != "pr-review-bot-test/1.0" {
		t.Fatalf("expected custom UA, got %q", gotUA)
	}
	if _, hasTemp := gotBody["temperature"]; hasTemp {
		t.Fatalf("temperature must not be sent by default")
	}
	if _, hasMax := gotBody["max_tokens"]; hasMax {
		t.Fatalf("max_tokens must not be sent by default")
	}
}

func TestUpsertPRCommentUpdatesInPlace(t *testing.T) {
	patched := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/9/comments"):
			_, _ = w.Write([]byte(`[{"id":77,"body":"<!-- pr-review-bot -->\nold"}]`))
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/issues/comments/77"):
			patched = true
			_, _ = w.Write([]byte(`{"id":77}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubAPIBase = srv.URL
	gh := newGitHubClient(cfg)
	action, err := gh.upsertPRComment(t.Context(), "demo/app", 9, commentMarker+"\nnew")
	if err != nil || !patched || action != "updated:77" {
		t.Fatalf("expected patch #77, got action=%s patched=%v err=%v", action, patched, err)
	}
}

func TestParsePRRef(t *testing.T) {
	repo, num, err := parsePRRef("acme/repo#42")
	if err != nil || repo != "acme/repo" || num != 42 {
		t.Fatalf("unexpected parse: %s %d %v", repo, num, err)
	}
	if _, _, err := parsePRRef("bad-ref"); err == nil {
		t.Fatal("expected error for bad ref")
	}
}
