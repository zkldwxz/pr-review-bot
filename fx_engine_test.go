package main

import (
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
	cfg.GitHubCloneBase = "file://" + filepath.Join(tmp, "src")

	pr := makePR(7, "abc1234", "demo/app", "demo/app", false)
	pr.Base.Ref = "main"
	ann := annotateDiff("diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-old\n+package main\n")

	t.Setenv("GITHUB_TOKEN", "should-not-leak")
	findings, meta, err := runFXReview(t.Context(), cfg, "", "demo/app", pr, "deep-model", ann, []string{"a.go"}, nil, false, "")
	if err != nil {
		t.Fatalf("runFXReview failed: %v", err)
	}
	if len(findings) != 1 || findings[0].Title != "测试问题" || meta.Steps != 3 || meta.ToolCalls != 1 {
		t.Fatalf("unexpected fx result: findings=%+v meta=%+v", findings, meta)
	}
}
