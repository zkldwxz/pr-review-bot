package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setupOCRRangeRepo 创建带 3 个提交的本地裸仓库，并把 head 推到 refs/pull/<n>/head，供 OCR 区间复审测试。
func setupOCRRangeRepo(t *testing.T, tmp, repo string, prNumber int) (prevSHA, headSHA string) {
	t.Helper()
	repoDir := filepath.Join(tmp, "src", repo+".git")
	work := filepath.Join(tmp, "work-"+strings.ReplaceAll(repo, "/", "-"))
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
	writeCommit := func(content, msg string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, "a.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(work, "add", "a.go")
		mustGit(work, "commit", "-q", "-m", msg)
		cmd := exec.Command("git", "rev-parse", "HEAD")
		cmd.Dir = work
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	writeCommit("package main\n", "init")
	prevSHA = writeCommit("package main\n\nfunc fix1() {}\n", "prev")
	headSHA = writeCommit("package main\n\nfunc fix1() {}\nfunc fix2() {}\n", "head")
	mustGit(work, "remote", "add", "origin", "file://"+repoDir)
	mustGit(work, "push", "-q", "origin", "main:refs/heads/main", fmt.Sprintf("HEAD:refs/pull/%d/head", prNumber))
	return prevSHA, headSHA
}

// writeFakeOCR 写入伪造 ocr 可执行脚本：记录 argv 与 env 到日志文件后执行 body。
func writeFakeOCR(t *testing.T, tmp, body string) (binPath, argsLog, envLog string) {
	t.Helper()
	binPath = filepath.Join(tmp, "fake-ocr")
	argsLog = filepath.Join(tmp, "ocr-args.log")
	envLog = filepath.Join(tmp, "ocr-env.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\nenv > %s\n%s\n", argsLog, envLog, body)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binPath, argsLog, envLog
}

func TestOCRFixReviewEndToEndWithFakeBinary(t *testing.T) {
	tmp := t.TempDir()
	prevSHA, headSHA := setupOCRRangeRepo(t, tmp, "demo/app", 21)
	bin, argsLog, envLog := writeFakeOCR(t, tmp, `cat <<'JSON'
{"status":"complete","llm":{"provider":"zcode","model":"glm-5.3-flashx"},"summary":{"files_reviewed":1,"comments":0,"total_tokens":1234,"elapsed":"1s"},"comments":[]}
JSON`)

	cfg := testConfig(filepath.Join(tmp, "state.json"))
	cfg.OCRBinary = bin
	cfg.OCRAPIBase = "https://api.z.ai/api/coding/paas/v4"
	cfg.OCRAPIKey = "ocr-secret-key"
	cfg.OCRModel = "glm-5.3-flashx"
	cfg.OCRTimeout = 20 * time.Second
	cfg.GitHubCloneBase = "file://" + filepath.Join(tmp, "src")
	pr := makePR(21, headSHA, "demo/app", "demo/app", false)
	pr.Base.Ref = "main"

	t.Setenv("GITHUB_TOKEN", "should-not-leak")
	res, meta, err := runOCRFixReview(t.Context(), cfg, "", "demo/app", pr, prevSHA, 1, "- `a.go:1` 🔴 **上轮空指针** — 需判空")
	if err != nil {
		t.Fatalf("runOCRFixReview failed: %v", err)
	}
	if res.Status != "complete" || len(res.Comments) != 0 || meta.Model != "glm-5.3-flashx" || meta.Files != 1 || meta.Tokens != 1234 {
		t.Fatalf("unexpected ocr result: res=%+v meta=%+v", res, meta)
	}

	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	argsText := string(argsBytes)
	for _, want := range []string{"review", "--from", prevSHA, "--to", headSHA, "--format", "json", "--audience", "agent", "--background", "上轮空指针"} {
		if !strings.Contains(argsText, want) {
			t.Fatalf("ocr args missing %q: %s", want, argsText)
		}
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	for _, want := range []string{
		"OCR_LLM_URL=https://api.z.ai/api/coding/paas/v4",
		"OCR_LLM_TOKEN=ocr-secret-key",
		"OCR_LLM_MODEL=glm-5.3-flashx",
		"OCR_LLM_PROTOCOL=openai",
		"OCR_LANGUAGE=Chinese",
	} {
		if !strings.Contains(envText, want) {
			t.Fatalf("ocr env missing %q: %s", want, envText)
		}
	}
	for _, banned := range []string{"GITHUB_TOKEN", "should-not-leak"} {
		if strings.Contains(envText, banned) {
			t.Fatalf("secret leaked into ocr env: %s", banned)
		}
	}
}

func TestReviewPRAutoApproveFixCommit(t *testing.T) {
	tmp := t.TempDir()
	prevSHA, headSHA := setupOCRRangeRepo(t, tmp, "demo/app", 21)
	fullDiff := "diff --git a/a.go b/a.go\n@@ -1 +1,2 @@\n package main\n+func fix1() {}\n"
	incDiff := "diff --git a/a.go b/a.go\n@@ -2 +2,2 @@\n+func fix2() {}\n"
	bin, _, _ := writeFakeOCR(t, tmp, `cat <<'JSON'
{"status":"complete","llm":{"provider":"zcode","model":"glm-5.3-flashx"},"summary":{"files_reviewed":1,"comments":0,"total_tokens":1000,"elapsed":"2s"},"comments":[]}
JSON`)

	cfg := testConfig(filepath.Join(tmp, "state.json"))
	cfg.ReviewEngine = "fx"
	cfg.FXBinary = filepath.Join(tmp, "should-not-run-fx")
	cfg.FXMinDiffChars = 0
	cfg.IncrementalReview = true
	cfg.AutoApproveFix = true
	cfg.OCRBinary = bin
	cfg.OCRAPIBase = "https://api.z.ai/api/coding/paas/v4"
	cfg.OCRAPIKey = "ocr-key"
	cfg.OCRModel = "glm-5.3-flashx"
	cfg.OCRTimeout = 20 * time.Second
	cfg.GitHubCloneBase = "file://" + filepath.Join(tmp, "src")
	gh := &fakeGitHub{
		diffs: map[string]string{"demo/app": fullDiff},
		compares: map[string]commitCompare{
			prevSHA + ".." + headSHA: {Status: "ahead", AheadBy: 1, TotalFiles: 1, Diff: incDiff},
		},
		priorFindings: map[string]string{prevSHA: "- `a.go:1` 🔴 **空指针** — 需判空"},
	}
	pr := makePR(21, headSHA, "demo/app", "demo/app", false)
	pr.Base.Ref = "main"
	llmCalled := false
	mockLLM := func(context.Context, Config, string, string, string) (string, error) {
		llmCalled = true
		return `{"findings":[]}`, nil
	}

	res, err := reviewPR(t.Context(), cfg, gh, "demo/app", pr, prevSHA, "", false, mockLLM)
	if err != nil {
		t.Fatalf("reviewPR failed: %v", err)
	}
	if res != "ocr-auto-approve" || llmCalled || len(gh.comments) != 0 {
		t.Fatalf("expected OCR auto approve only: res=%q llmCalled=%v comments=%v", res, llmCalled, gh.comments)
	}
	if len(gh.reviews) != 1 || gh.reviews[0].Event != "APPROVE" || gh.reviews[0].CommitID != headSHA || len(gh.reviews[0].Comments) != 0 {
		t.Fatalf("expected APPROVE review, got %+v", gh.reviews)
	}
	if !strings.Contains(gh.reviews[0].Body, commentMarker) || !strings.Contains(gh.reviews[0].Body, "自动批准") {
		t.Fatalf("unexpected approve body: %s", gh.reviews[0].Body)
	}
}

func TestReviewPRAutoApproveFixCommitFallsBack(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "ocr_comments",
			body: `cat <<'JSON'
{"status":"complete","llm":{"provider":"zcode","model":"glm-5.3-flashx"},"summary":{"files_reviewed":1,"comments":1,"total_tokens":1000,"elapsed":"2s"},"comments":[{"path":"a.go","start_line":2,"end_line":2,"content":"仍然没有判空"}]}
JSON`,
		},
		{
			name: "ocr_error",
			body: `echo "ocr boom" >&2; exit 1`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			prevSHA, headSHA := setupOCRRangeRepo(t, tmp, "demo/app", 22)
			fullDiff := "diff --git a/a.go b/a.go\n@@ -1 +1,2 @@\n package main\n+func fix1() {}\n"
			incDiff := "diff --git a/a.go b/a.go\n@@ -2 +2,2 @@\n+func fix2() {}\n"
			bin, _, _ := writeFakeOCR(t, tmp, tc.body)

			cfg := testConfig(filepath.Join(tmp, "state.json"))
			cfg.ReviewEngine = "llm"
			cfg.ReviewVerifyPass = false
			cfg.IncrementalReview = true
			cfg.AutoApproveFix = true
			cfg.OCRBinary = bin
			cfg.OCRAPIBase = "https://api.z.ai/api/coding/paas/v4"
			cfg.OCRAPIKey = "ocr-key"
			cfg.OCRModel = "glm-5.3-flashx"
			cfg.OCRTimeout = 20 * time.Second
			cfg.GitHubCloneBase = "file://" + filepath.Join(tmp, "src")
			gh := &fakeGitHub{
				diffs: map[string]string{"demo/app": fullDiff},
				compares: map[string]commitCompare{
					prevSHA + ".." + headSHA: {Status: "ahead", AheadBy: 1, TotalFiles: 1, Diff: incDiff},
				},
				priorFindings: map[string]string{prevSHA: "- `a.go:1` 🔴 **空指针** — 需判空"},
			}
			pr := makePR(22, headSHA, "demo/app", "demo/app", false)
			pr.Base.Ref = "main"
			llmCalled := false
			mockLLM := func(context.Context, Config, string, string, string) (string, error) {
				llmCalled = true
				return `{"findings":[]}`, nil
			}

			if _, err := reviewPR(t.Context(), cfg, gh, "demo/app", pr, prevSHA, "", false, mockLLM); err != nil {
				t.Fatalf("reviewPR failed: %v", err)
			}
			if !llmCalled || len(gh.reviews) != 0 || len(gh.comments) != 1 {
				t.Fatalf("expected fallback to regular review: llmCalled=%v reviews=%d comments=%d", llmCalled, len(gh.reviews), len(gh.comments))
			}
		})
	}
}
