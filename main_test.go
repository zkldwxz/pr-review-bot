package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	rules    string
	loaded   []string
	comments []string
	reviews  []pullReviewRequest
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
func (f *fakeGitHub) getRepoRules(_ context.Context, _, _ string) (string, []string) {
	return f.rules, f.loaded
}
func (f *fakeGitHub) upsertPRComment(_ context.Context, _ string, _ int, body string) (string, error) {
	f.comments = append(f.comments, body)
	return "created", nil
}
func (f *fakeGitHub) createPRReview(_ context.Context, _ string, _ int, req pullReviewRequest) (string, error) {
	f.reviews = append(f.reviews, req)
	return "review:1", nil
}
func (f *fakeGitHub) authToken(context.Context, string) (string, error) {
	return "test-token", nil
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
	llm := func(_ context.Context, _ Config, model, _, _ string) (string, error) {
		calls++
		if model != "fast-model" {
			t.Fatalf("expected fast-model, got %s", model)
		}
		return `{"findings":[]}`, nil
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
	cfg.LLMModelVerify = "verify-model"
	cfg.ReviewVerifyPass = true
	gh := &fakeGitHub{
		repos: []string{"demo/app"},
		prs:   map[string][]PR{"demo/app": {makePR(2, "abc1234", "demo/app", "demo/app", false)}},
		diffs: map[string]string{"demo/app": "diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-old\n+ok\n"},
	}
	var seen []string
	used, err := reviewPR(t.Context(), cfg, gh, "demo/app", gh.prs["demo/app"][0], "", false, func(_ context.Context, _ Config, model, sysPrompt, _ string) (string, error) {
		seen = append(seen, model)
		if sysPrompt == verifierSystemPrompt {
			return `{"results":[{"index":0,"keep":true,"reason":"ok"}]}`, nil
		}
		if model == "fast-model" {
			return "", errors.New("primary down")
		}
		return `{"findings":[{"severity":"bug","path":"a.go","line":1,"title":"有问题","summary":"需要修复"}]}`, nil
	})
	if err != nil || used != "backup-model" || len(seen) != 3 || len(gh.reviews) != 1 || len(gh.reviews[0].Comments) != 1 {
		t.Fatalf("fallback+verify failed: used=%s seen=%v reviews=%+v err=%v", used, seen, gh.reviews, err)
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
	out, err := callOpenAICompatible(t.Context(), cfg, "fast-model", "sys", "diff")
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

func generateTestRSAKey(t *testing.T) (*rsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs1 := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	der8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der8,
	})
	return key, pkcs1, pkcs8
}

func verifyJWT(t *testing.T, pub *rsa.PublicKey, token string, wantIss string) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}
	signingInput := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	digest := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("JWT signature invalid: %v", err)
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.Iss != wantIss {
		t.Fatalf("expected iss=%q, got %q", wantIss, claims.Iss)
	}
	if claims.Exp <= claims.Iat || claims.Exp-claims.Iat > 600 {
		t.Fatalf("unexpected JWT lifetime: iat=%d exp=%d", claims.Iat, claims.Exp)
	}
}

func TestParseRSAPrivateKeyFormats(t *testing.T) {
	_, pkcs1, pkcs8 := generateTestRSAKey(t)
	if _, err := parseRSAPrivateKey(pkcs1); err != nil {
		t.Fatalf("pkcs1 parse failed: %v", err)
	}
	if _, err := parseRSAPrivateKey(pkcs8); err != nil {
		t.Fatalf("pkcs8 parse failed: %v", err)
	}
	if _, err := parseRSAPrivateKey([]byte("not-a-pem")); err == nil {
		t.Fatal("expected error for invalid PEM")
	}
}

func TestGitHubAppAuthLifecycleAndListRepos(t *testing.T) {
	key, _, _ := generateTestRSAKey(t)
	baseNow := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	var curNow atomic.Int64
	curNow.Store(baseNow.Unix())
	getNow := func() time.Time { return time.Unix(curNow.Load(), 0).UTC() }

	var installLookups atomic.Int32
	var tokenExchanges atomic.Int32
	var hitUserRepos atomic.Bool
	var hitInstRepos atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
			verifyJWT(t, &key.PublicKey, auth, "123456")
			installLookups.Add(1)
			_, _ = w.Write([]byte(`[{"id":111,"account":{"login":"other"}},{"id":222,"account":{"login":"Demo"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/222/access_tokens":
			verifyJWT(t, &key.PublicKey, auth, "123456")
			n := tokenExchanges.Add(1)
			exp := getNow().Add(1 * time.Hour).Format(time.RFC3339)
			_, _ = w.Write([]byte(`{"token":"ghs_tok_` + string(rune('0'+n)) + `","expires_at":"` + exp + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
			hitInstRepos.Store(true)
			if auth != "ghs_tok_1" && auth != "ghs_tok_2" {
				t.Errorf("unexpected installation token: %q", auth)
			}
			_, _ = w.Write([]byte(`{"repositories":[{"full_name":"demo/active","archived":false},{"full_name":"demo/old","archived":true},{"full_name":"demo/ignored","archived":false}]}`))
		case r.URL.Path == "/user/repos":
			hitUserRepos.Store(true)
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubToken = ""
	cfg.GitHubAppID = "123456"
	cfg.GitHubAppPrivateKey = key
	cfg.GitHubAPIBase = srv.URL
	cfg.IgnoreRepos["demo/ignored"] = true

	gh := newGitHubClient(cfg)
	gh.appAuth.now = getNow

	repos, err := gh.listRepos(t.Context(), cfg)
	if err != nil {
		t.Fatalf("listRepos app mode failed: %v", err)
	}
	if len(repos) != 1 || repos[0] != "demo/active" {
		t.Fatalf("unexpected repos: %v", repos)
	}
	if hitUserRepos.Load() || !hitInstRepos.Load() {
		t.Fatalf("expected /installation/repositories only, user=%v inst=%v", hitUserRepos.Load(), hitInstRepos.Load())
	}

	// Token is cached across calls while more than 2 minutes remain.
	curNow.Store(baseNow.Add(50 * time.Minute).Unix())
	if _, err := gh.listRepos(t.Context(), cfg); err != nil {
		t.Fatalf("second listRepos failed: %v", err)
	}
	if installLookups.Load() != 1 || tokenExchanges.Load() != 1 {
		t.Fatalf("expected cached token, lookups=%d exchanges=%d", installLookups.Load(), tokenExchanges.Load())
	}

	// Within 2 minutes of expiry, refreshes installation token without re-resolving installation ID.
	curNow.Store(baseNow.Add(59 * time.Minute).Unix())
	if _, err := gh.listRepos(t.Context(), cfg); err != nil {
		t.Fatalf("refresh listRepos failed: %v", err)
	}
	if installLookups.Load() != 1 || tokenExchanges.Load() != 2 {
		t.Fatalf("expected single refresh, lookups=%d exchanges=%d", installLookups.Load(), tokenExchanges.Load())
	}
}

func TestLoadConfigGitHubApp(t *testing.T) {
	_, pkcs1, _ := generateTestRSAKey(t)
	pemPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(pemPath, pkcs1, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITHUB_APP_ID", "987654")
	t.Setenv("GITHUB_APP_INSTALLATION_ID", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", pemPath)
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	t.Setenv("GITHUB_OWNER", "demo")
	t.Setenv("REVIEW_API_BASE", "https://api.example.com/v1")
	t.Setenv("REVIEW_API_KEY", "test-key")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected valid App config, got %v", err)
	}
	if cfg.GitHubAppID != "987654" || cfg.GitHubAppPrivateKey == nil {
		t.Fatalf("unexpected App config: id=%q key=%v", cfg.GitHubAppID, cfg.GitHubAppPrivateKey != nil)
	}

	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", "")
	if _, err := loadConfig(); err == nil {
		t.Fatal("expected error when App private key is missing")
	}
}

func TestGetPRDiffFromFilesEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/demo/app/pulls/12/files" {
			_, _ = w.Write([]byte(`[
				{"filename":"main.go","status":"modified","patch":"@@ -1 +1 @@\n-old\n+new"},
				{"filename":"web/package-lock.json","status":"modified","patch":"@@ -1 +1 @@\n+junk"}
			]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubAPIBase = srv.URL
	gh := newGitHubClient(cfg)

	raw, err := gh.getPRDiff(t.Context(), "demo/app", 12)
	if err != nil {
		t.Fatalf("getPRDiff failed: %v", err)
	}
	filtered, kept, skipped := filterDiff(raw)
	if len(kept) != 1 || kept[0] != "main.go" || len(skipped) != 1 || skipped[0] != "web/package-lock.json" {
		t.Fatalf("unexpected filter result: kept=%v skipped=%v raw=%q", kept, skipped, raw)
	}
	if !strings.Contains(filtered, "+new") || strings.Contains(filtered, "junk") {
		t.Fatalf("unexpected filtered diff: %q", filtered)
	}
}

func TestGitHubAppMultiOwnerIsolation(t *testing.T) {
	key, _, _ := generateTestRSAKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
			_, _ = w.Write([]byte(`[{"id":10,"account":{"login":"my-org"}},{"id":20,"account":{"login":"my-user"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/10/access_tokens":
			_, _ = w.Write([]byte(`{"token":"ghs_org","expires_at":"2030-01-01T00:00:00Z"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/20/access_tokens":
			_, _ = w.Write([]byte(`{"token":"ghs_user","expires_at":"2030-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
			if auth == "ghs_org" {
				_, _ = w.Write([]byte(`{"repositories":[{"full_name":"my-org/priv","archived":false}]}`))
			} else if auth == "ghs_user" {
				_, _ = w.Write([]byte(`{"repositories":[{"full_name":"my-user/pub","archived":false}]}`))
			} else {
				w.WriteHeader(http.StatusUnauthorized)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/my-org/priv/pulls/1":
			if auth != "ghs_org" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"number":1,"state":"open"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/my-user/pub/pulls/2":
			if auth != "ghs_user" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"number":2,"state":"open"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubToken = ""
	cfg.GitHubOwner = "my-org,my-user"
	cfg.GitHubAppID = "123456"
	cfg.GitHubAppPrivateKey = key
	cfg.GitHubAPIBase = srv.URL

	gh := newGitHubClient(cfg)
	repos, err := gh.listRepos(t.Context(), cfg)
	if err != nil {
		t.Fatalf("multi-owner listRepos failed: %v", err)
	}
	if len(repos) != 2 || repos[0] != "my-org/priv" || repos[1] != "my-user/pub" {
		t.Fatalf("unexpected repos: %v", repos)
	}
	if _, err := gh.getPR(t.Context(), "my-org/priv", 1); err != nil {
		t.Fatalf("org getPR failed: %v", err)
	}
	if _, err := gh.getPR(t.Context(), "my-user/pub", 2); err != nil {
		t.Fatalf("user getPR failed: %v", err)
	}
}
