package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFXSettingsJSONNoSecretLeak(t *testing.T) {
	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.LLMAPIKey = "super-secret-value"
	cfg.LLMAPIBase = "https://api.example.com/v1"
	cfg.LLMModelFast = "fast-m"

	b, err := fxSettingsJSON(cfg, "deep-m")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	if strings.Contains(text, "super-secret-value") {
		t.Fatalf("API key leaked into settings.json: %s", text)
	}
	var parsed struct {
		Providers map[string]struct {
			Protocol      string                    `json:"protocol"`
			BaseURL       string                    `json:"base_url"`
			ReviewerModel string                    `json:"reviewer_model"`
			Auth          map[string]string         `json:"auth"`
			ModelMetadata map[string]map[string]any `json:"model_metadata"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("invalid settings JSON: %v", err)
	}
	p := parsed.Providers["review"]
	if p.Protocol != "openai-chat-completions" || p.Auth["env"] != "FX_LLM_API_KEY" || p.ReviewerModel != "fast-m" {
		t.Fatalf("unexpected provider config: %+v", p)
	}
	if _, ok := p.ModelMetadata["deep-m"]; !ok {
		t.Fatalf("missing deep-m in model_metadata: %+v", p.ModelMetadata)
	}
}

func TestParseFXEnvelope(t *testing.T) {
	raw := []byte(`{"output":"partial","final_output":"{\"findings\":[]}","exit_code":0,"steps":12,"tool_calls":[{},{}],"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_tokens":800}}`)
	text, meta, err := parseFXEnvelope(raw)
	if err != nil {
		t.Fatalf("parseFXEnvelope failed: %v", err)
	}
	if text != `{"findings":[]}` || meta.Steps != 12 || meta.ToolCalls != 2 || meta.CacheReadTokens != 800 {
		t.Fatalf("unexpected result: text=%q meta=%+v", text, meta)
	}

	if _, _, err := parseFXEnvelope([]byte(`{"exit_code":1,"error":"InvalidObject"}`)); err == nil {
		t.Fatal("expected error for non-zero exit_code")
	}
}

func TestFXChildEnvStripsGitHubSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_should_not_leak")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "pem_should_not_leak")
	t.Setenv("GITHUB_APP_ID", "99999")
	env := fxChildEnv("/tmp/home", "/tmp/fx-home", "/tmp/t", "llm-key")
	joined := strings.Join(env, "\n")
	for _, banned := range []string{"GITHUB_TOKEN", "GITHUB_APP_PRIVATE_KEY", "GITHUB_APP_ID", "ghp_should_not_leak", "pem_should_not_leak"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("secret leaked into fx child env: %s", banned)
		}
	}
	if !strings.Contains(joined, "FX_LLM_API_KEY=llm-key") {
		t.Fatalf("missing FX_LLM_API_KEY in child env: %s", joined)
	}
}

func TestRunFXReviewEndToEndWithFakeBinary(t *testing.T) {
	// Skip clone check only? No, test real git fetch error handling via httptest?
	// Even better: create a local bare repo with a PR ref so clonePRReadOnly exercises real git!
	tmp := t.TempDir()
	fakeFX := filepath.Join(tmp, "fx")
	script := `#!/bin/sh
if [ -n "$GITHUB_TOKEN" ] || [ -n "$GITHUB_APP_PRIVATE_KEY" ]; then
  echo '{"exit_code":1,"error":"secret_leaked"}'
  exit 1
fi
if [ ! -f "$FX_HOME/settings.json" ]; then
  echo '{"exit_code":1,"error":"missing_settings"}'
  exit 1
fi
echo '{"exit_code":0,"steps":3,"tool_calls":[{}],"usage":{"input_tokens":500,"output_tokens":100,"cache_read_tokens":300},"final_output":"{\"findings\":[{\"severity\":\"bug\",\"path\":\"a.go\",\"line\":1,\"title\":\"测试问题\",\"summary\":\"命中行内评论\"}]}"}'
`
	if err := os.WriteFile(fakeFX, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a local git HTTP server? No, git supports file:// via cloneBase!
	repoDir := filepath.Join(tmp, "src", "demo", "app.git")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(tmp, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
	mustGit := func(dir string, args ...string) {
		t.Helper()
		if err := runGit(t.Context(), dir, env, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(repoDir, "init", "--bare", "-q")
	mustGit(work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "a.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(work, "add", "a.go")
	mustGit(work, "commit", "-q", "-m", "init")
	mustGit(work, "remote", "add", "origin", "file://"+repoDir)
	mustGit(work, "push", "-q", "origin", "main:refs/heads/main", "HEAD:refs/pull/7/head")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(tmp, "state.json"))
	cfg.ReviewEngine = "fx"
	cfg.FXBinary = fakeFX
	cfg.FXTimeout = 15 * time.Second
	cfg.FXMaxSteps = 20
	cfg.GitHubCloneBase = "file://" + filepath.Join(tmp, "src")

	pr := makePR(7, "abc1234", "demo/app", "demo/app", false)
	pr.Base.Ref = "main"
	ann := annotateDiff("diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-old\n+package main\n")

	t.Setenv("GITHUB_TOKEN", "should-not-leak")
	findings, meta, err := runFXReview(t.Context(), cfg, "", "demo/app", pr, "deep-model", ann, []string{"a.go"}, nil, false, "", reviewScope{})
	if err != nil {
		t.Fatalf("runFXReview failed: %v", err)
	}
	if len(findings) != 1 || findings[0].Title != "测试问题" || meta.Steps != 3 || meta.ToolCalls != 1 {
		t.Fatalf("unexpected fx result: findings=%+v meta=%+v", findings, meta)
	}
}

func TestFXSettingsJSONMaxAgentSteps(t *testing.T) {
	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.FXMaxSteps = 0
	b0, err := fxSettingsJSON(cfg, "m")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b0), "max_agent_steps") {
		t.Fatalf("expected max_agent_steps omitted when 0: %s", b0)
	}
	cfg.FXMaxSteps = 20
	b1, err := fxSettingsJSON(cfg, "m")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(b1, &parsed); err != nil {
		t.Fatal(err)
	}
	if got := parsed["max_agent_steps"]; got != float64(20) {
		t.Fatalf("expected max_agent_steps=20, got %#v", got)
	}
	if got := parsed["context"]; got != false {
		t.Fatalf("expected context=false to prevent duplicate AGENTS.md loading, got %#v", got)
	}
	tp, ok := parsed["tool_placement"].(map[string]any)
	if !ok || tp["edit_file"] != "on_demand" || tp["write_file"] != "on_demand" || tp["web_fetch"] != "on_demand" {
		t.Fatalf("unexpected tool_placement: %#v", parsed["tool_placement"])
	}
}

func TestBuildFXReviewPromptBudgetInlineAndIncremental(t *testing.T) {
	pr := makePR(9, "head9999", "demo/app", "demo/app", false)
	medDiff := strings.Repeat("[L1] +x := 1\n", 4000) // ~52KB, above old 24KB limit but below 80KB

	fullPrompt := buildFXReviewPrompt("demo/app", pr, []string{"a.go"}, nil, false, 60000, 28, "", medDiff, "rule1", reviewScope{})
	if !strings.Contains(fullPrompt, "目标 3–5 个回合") || !strings.Contains(fullPrompt, "硬上限 28 回合") {
		t.Fatalf("expected tight 3-5 turn target even with high ceiling, got: %s", fullPrompt[:400])
	}
	if strings.Contains(fullPrompt, "24 步") {
		t.Fatalf("must not relax target to 24 steps: %s", fullPrompt[:400])
	}
	if !strings.Contains(fullPrompt, "```diff\n"+medDiff[:64]) || strings.Contains(fullPrompt, "保存到 `") {
		t.Fatalf("expected 52KB diff inlined directly instead of pr.diff file")
	}

	incPrompt := buildFXReviewPrompt("demo/app", pr, []string{"a.go"}, nil, false, 60000, 12, "", "[L2] +ok\n", "", reviewScope{
		Incremental:   true,
		PrevSHA:       "prev1111",
		PriorFindings: "- `a.go:10` 🔴 **旧空指针** — 需要判空",
		FullFileCount: 12,
	})
	for _, want := range []string{"目标 2–3 个回合", "prev111..head999", "上轮审查指出的问题", "旧空指针", "共 12 个文件"} {
		if !strings.Contains(incPrompt, want) {
			t.Fatalf("incremental prompt missing %q", want)
		}
	}

	hugeDiff := strings.Repeat("a", fxInlineDiffMaxBytes+100)
	spilledPrompt := buildFXReviewPrompt("demo/app", pr, []string{"a.go"}, nil, false, 100000, 12, "/tmp/pr.diff", hugeDiff, "", reviewScope{})
	if !strings.Contains(spilledPrompt, "/tmp/pr.diff") {
		t.Fatalf("expected oversized diff to reference pr.diff path")
	}
}

func TestReviewPRRepairsMalformedFXOutput(t *testing.T) {
	tmp := t.TempDir()
	fakeFX := filepath.Join(tmp, "fx")
	script := `#!/bin/sh
echo '{"exit_code":0,"steps":18,"tool_calls":[{}],"usage":{"input_tokens":500,"output_tokens":100,"cache_read_tokens":300},"final_output":"{findings:[{severity:\"bug\",path:\"a.go\",line:1,title:\"未判空\",summary:\"会崩\"}]}"}'
`
	if err := os.WriteFile(fakeFX, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(tmp, "src", "demo", "app.git")
	work := filepath.Join(tmp, "work")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
	mustGit := func(dir string, args ...string) {
		t.Helper()
		if err := runGit(t.Context(), dir, env, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(repoDir, "init", "--bare", "-q")
	mustGit(work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "a.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(work, "add", "a.go")
	mustGit(work, "commit", "-q", "-m", "init")
	mustGit(work, "remote", "add", "origin", "file://"+repoDir)
	mustGit(work, "push", "-q", "origin", "main:refs/heads/main", "HEAD:refs/pull/8/head")

	cfg := testConfig(filepath.Join(tmp, "state.json"))
	cfg.ReviewEngine = "fx"
	cfg.FXBinary = fakeFX
	cfg.FXTimeout = 15 * time.Second
	cfg.FXMinDiffChars = 1
	cfg.GitHubCloneBase = "file://" + filepath.Join(tmp, "src")
	cfg.LoadRepoRules = false

	gh := &fakeGitHub{diffs: map[string]string{"demo/app": "diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-old\n+package main\n"}}
	repairCalls := 0
	mockLLM := func(_ context.Context, _ Config, _, _, user string) (string, error) {
		repairCalls++
		if !strings.Contains(user, "未判空") {
			t.Fatalf("expected raw fx text passed to repair LLM, got %q", user)
		}
		return `{"findings":[{"severity":"bug","path":"a.go","line":1,"title":"未判空","summary":"会崩"}]}`, nil
	}
	pr := makePR(8, "abc1234", "demo/app", "demo/app", false)
	pr.Base.Ref = "main"
	if _, err := reviewPR(t.Context(), cfg, gh, "demo/app", pr, "", "", false, mockLLM); err != nil {
		t.Fatalf("reviewPR failed: %v", err)
	}
	if repairCalls != 1 || len(gh.reviews) != 1 || len(gh.reviews[0].Comments) != 1 {
		t.Fatalf("unexpected repair flow: repairCalls=%d reviews=%+v", repairCalls, gh.reviews)
	}
}
