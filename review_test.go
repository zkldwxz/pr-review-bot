package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnnotateDiffAndLineValidation(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/cmd/main.go b/cmd/main.go",
		"@@ -10,3 +20,4 @@ func run() {",
		" ctx := context.Background()",
		"-oldCall()",
		"+newCall()",
		"+return err",
	}, "\n")
	ann := annotateDiff(diff)
	if !strings.Contains(ann.Text, "[L20]  ctx := context.Background()") {
		t.Fatalf("missing L20 context annotation: %s", ann.Text)
	}
	if !strings.Contains(ann.Text, "[DEL] -oldCall()") {
		t.Fatalf("missing DEL annotation: %s", ann.Text)
	}
	if !strings.Contains(ann.Text, "[L21] +newCall()") || !strings.Contains(ann.Text, "[L22] +return err") {
		t.Fatalf("missing added line annotations: %s", ann.Text)
	}
	valid := ann.ValidRightLines["cmd/main.go"]
	if !valid[20] || !valid[21] || !valid[22] || valid[23] {
		t.Fatalf("unexpected valid line set: %v", valid)
	}
}

func TestParseFindingsAndVerifyJSON(t *testing.T) {
	raw := "```json\n{\"findings\":[{\"severity\":\"bug\",\"path\":\"./a.go\",\"start_line\":10,\"line\":12,\"title\":\"空指针\",\"summary\":\"可能 panic\",\"fix\":\"判空\"},{\"severity\":\"warning\",\"path\":\"b.go\",\"line\":5,\"title\":\"疑似误报\",\"summary\":\"忽略\"}]}\n```"
	findings, err := parseFindingsJSON(raw)
	if err != nil {
		t.Fatalf("parseFindingsJSON failed: %v", err)
	}
	if len(findings) != 2 || findings[0].Path != "a.go" || findings[0].Severity != "bug" {
		t.Fatalf("unexpected findings: %+v", findings)
	}

	kept, err := parseVerifyJSON(`{"results":[{"index":0,"keep":true,"reason":"real"},{"index":1,"keep":false,"reason":"noise"}]}`, findings)
	if err != nil {
		t.Fatalf("parseVerifyJSON failed: %v", err)
	}
	if len(kept) != 1 || kept[0].Title != "空指针" {
		t.Fatalf("unexpected kept findings: %+v", kept)
	}
}

func TestBuildReviewPayloadDevinStyle(t *testing.T) {
	valid := map[string]map[int]bool{
		"a.go": {10: true, 12: true},
	}
	findings := []reviewFinding{
		{
			Severity:   "bug",
			Path:       "a.go",
			StartLine:  10,
			Line:       12,
			Title:      "复用已失效代理",
			Summary:    "重试前未记录代理连接失败。",
			Details:    "单通道下三次重试全打到同一个死出口。",
			Example:    "代理拒绝连接且无直连路由。",
			Fix:        "单独保留代理连接错误并计入失败次数。",
			Suggestion: "return err",
		},
		{
			Severity: "warning",
			Path:     "other.go",
			Line:     99,
			Title:    "跨文件风险",
			Summary:  "未在 diff hunk 中但仍需提示。",
		},
	}
	req := buildReviewPayload("abcdef1234567", findings, valid, 2, 0, 3, false, 60000, "fast", "deep", []string{"REVIEW.md"}, "")
	if req.Event != "COMMENT" || req.CommitID != "abcdef1234567" {
		t.Fatalf("unexpected review header: %+v", req)
	}
	if len(req.Comments) != 1 {
		t.Fatalf("expected 1 inline comment, got %d", len(req.Comments))
	}
	c := req.Comments[0]
	if c.Path != "a.go" || c.Line != 12 || c.StartLine != 10 || c.Side != "RIGHT" || c.StartSide != "RIGHT" {
		t.Fatalf("unexpected inline anchor: %+v", c)
	}
	if !strings.Contains(c.Body, "<details>") || !strings.Contains(c.Body, "```suggestion\nreturn err\n```") {
		t.Fatalf("missing Devin details/suggestion block: %s", c.Body)
	}
	if !strings.Contains(req.Body, "发现 **2** 个潜在问题") || !strings.Contains(req.Body, "跨文件风险") || !strings.Contains(req.Body, "初审 3 → 复核保留 2") {
		t.Fatalf("unexpected summary body: %s", req.Body)
	}
}

func TestGetRepoRulesAndCreatePRReview(t *testing.T) {
	var posted pullReviewRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/app/contents/REVIEW.md":
			if r.URL.Query().Get("ref") != "main" {
				t.Errorf("expected ref=main, got %q", r.URL.Query().Get("ref"))
			}
			_, _ = w.Write([]byte("禁止吞错误"))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/demo/app/contents/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/demo/app/pulls/5/reviews":
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(`{"id":9001}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubAPIBase = srv.URL
	gh := newGitHubClient(cfg)

	rules, loaded := gh.getRepoRules(t.Context(), "demo/app", "main")
	if len(loaded) != 1 || loaded[0] != "REVIEW.md" || !strings.Contains(rules, "禁止吞错误") {
		t.Fatalf("unexpected rules: loaded=%v rules=%q", loaded, rules)
	}
	res, err := gh.createPRReview(t.Context(), "demo/app", 5, pullReviewRequest{
		CommitID: "abc",
		Event:    "COMMENT",
		Body:     "ok",
		Comments: []inlineReviewComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "hi"}},
	})
	if err != nil || res != "review:9001(inline:1)" || len(posted.Comments) != 1 {
		t.Fatalf("createPRReview failed: res=%q posted=%+v err=%v", res, posted, err)
	}
}

func TestGetRepoRulesGracefulOn403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubAPIBase = srv.URL
	gh := newGitHubClient(cfg)

	rules, loaded := gh.getRepoRules(t.Context(), "demo/app", "main")
	if rules != "" || len(loaded) != 0 {
		t.Fatalf("expected empty fallback on 403, got rules=%q loaded=%v", rules, loaded)
	}
}

func TestTruncateUTF8PreservesRunes(t *testing.T) {
	s := strings.Repeat("中", 10) // 30 bytes
	got := truncateUTF8(s, 11)
	if len(got) != 9 || got != "中中中" {
		t.Fatalf("unexpected truncateUTF8 result: %q (len=%d)", got, len(got))
	}
	if !strings.HasPrefix(truncateUTF8("abc", 10), "abc") {
		t.Fatal("short string must remain unchanged")
	}
}

func TestParseFindingsJSONHandlesProseFenceCommentsAndTrailingComma(t *testing.T) {
	raw := "检查时注意 {ctx} 上下文，最终结果如下：\n```json\n{\n  // 保留字符串内 URL\n  \"findings\": [\n    {\"severity\": \"bug\", \"path\": \"a.go\", \"line\": 12, \"title\": \"URL被截断\", \"summary\": \"见 https://example.com/a//b\",},\n  ],\n}\n```\n补充说明：{done}"
	findings, err := parseFindingsJSON(raw)
	if err != nil {
		t.Fatalf("parseFindingsJSON failed: %v", err)
	}
	if len(findings) != 1 || findings[0].Summary != "见 https://example.com/a//b" {
		t.Fatalf("unexpected findings: %+v", findings)
	}
}

func TestDecodeReviewPayloadRejectsMissingRequiredKey(t *testing.T) {
	if _, err := parseFindingsJSON(`{"note":"looks fine"}`); err == nil {
		t.Fatal("expected error when findings key is missing")
	}
	if _, err := parseVerifyJSON(`{"note":"ok"}`, []reviewFinding{{Title: "x"}}); err == nil {
		t.Fatal("expected error when results key is missing")
	}
}

func TestRepairFindingsJSON(t *testing.T) {
	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	calls := 0
	mockLLM := func(_ context.Context, _ Config, model, sys, user string) (string, error) {
		calls++
		if !strings.Contains(sys, "JSON") || !strings.Contains(user, "title: 未判空") {
			t.Fatalf("unexpected repair prompt: sys=%q user=%q", sys, user)
		}
		return `{"findings":[{"severity":"bug","path":"a.go","line":7,"title":"未判空","summary":"可能 panic"}]}`, nil
	}
	got, err := repairFindingsJSON(t.Context(), cfg, "fast-m", `{findings:[{title: 未判空}]}`, mockLLM)
	if err != nil {
		t.Fatalf("repairFindingsJSON failed: %v", err)
	}
	if calls != 1 || len(got) != 1 || got[0].Title != "未判空" {
		t.Fatalf("unexpected repair result: calls=%d got=%+v", calls, got)
	}

	failLLM := func(_ context.Context, _ Config, _, _, _ string) (string, error) {
		return `still broken`, nil
	}
	if _, err := repairFindingsJSON(t.Context(), cfg, "fast-m", "broken", failLLM); err == nil {
		t.Fatal("expected error when repaired output is still invalid")
	}
}

func TestCompareCommitsAndLastBotReviewSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/app/compare/sha1111...sha2222":
			_, _ = w.Write([]byte(`{
				"status": "ahead",
				"ahead_by": 1,
				"behind_by": 0,
				"commits": [{"parents": [{"sha": "sha1111"}]}],
				"files": [{"filename": "a.go", "status": "modified", "patch": "@@ -1 +1 @@\n-old\n+new"}]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/app/compare/sha1111...sha_merge":
			_, _ = w.Write([]byte(`{
				"status": "ahead",
				"behind_by": 0,
				"commits": [{"parents": [{"sha": "sha1111"}, {"sha": "main999"}]}],
				"files": [{"filename": "main_only.go", "status": "modified", "patch": "@@ -1 +1 @@\n-a\n+b"}]
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/app/pulls/15/reviews":
			_, _ = w.Write([]byte(`[
				{"id": 100, "commit_id": "sha0000", "body": "<!-- pr-review-bot -->\n**PR-Review-Bot** 发现 **1** 个潜在问题。\n\n🔴 **旧轮问题**（` + "`old.go:1`" + `）\n\n不应出现\n\n<sub>commit old</sub>"},
				{"id": 200, "commit_id": "sha1111", "body": "<!-- pr-review-bot -->\n**PR-Review-Bot** 发现 **2** 个潜在问题。\n\n🔴 **域隔离违规**（` + "`spot.go:29`" + `）\n\n直接引了内部包。\n\n<sub>commit sha1111</sub>"}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/app/pulls/15/comments":
			_, _ = w.Write([]byte(`[
				{"pull_request_review_id": 100, "path": "old.go", "line": 1, "body": "<!-- pr-review-bot -->\n🔴 **旧轮行内**"},
				{"pull_request_review_id": 200, "path": "sync.go", "line": null, "original_line": 272, "body": "<!-- pr-review-bot -->\n🔴 **终态任务被丢弃**\n\n再改写被 ON CONFLICT 吞掉。\n\n<details>\n<summary>详情</summary>\n很长的展开内容\n</details>"}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.GitHubAPIBase = srv.URL
	gh := newGitHubClient(cfg)

	cmp, err := gh.compareCommits(t.Context(), "demo/app", "sha1111", "sha2222")
	if err != nil || cmp.Status != "ahead" || cmp.AheadBy != 1 || cmp.HasMerge || cmp.TotalFiles != 1 || !strings.Contains(cmp.Diff, "+new") {
		t.Fatalf("unexpected ahead compare: %+v err=%v", cmp, err)
	}
	cmpMerge, err := gh.compareCommits(t.Context(), "demo/app", "sha1111", "sha_merge")
	if err != nil || !cmpMerge.HasMerge {
		t.Fatalf("expected HasMerge=true for merge commit, got %+v err=%v", cmpMerge, err)
	}

	summary := gh.getLastBotReviewSummary(t.Context(), "demo/app", 15, "sha1111")
	for _, want := range []string{"域隔离违规", "sync.go:272", "终态任务被丢弃", "再改写被 ON CONFLICT 吞掉"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q: %s", want, summary)
		}
	}
	for _, banned := range []string{"旧轮问题", "旧轮行内", "很长的展开内容"} {
		if strings.Contains(summary, banned) {
			t.Fatalf("summary should not contain %q: %s", banned, summary)
		}
	}
	if empty := gh.getLastBotReviewSummary(t.Context(), "demo/app", 15, "sha_clean"); empty != "" {
		t.Fatalf("expected empty summary when prevSHA had no review with findings, got %q", empty)
	}
}
