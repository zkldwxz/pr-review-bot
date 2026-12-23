package main

import (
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
	req := buildReviewPayload("abcdef1234567", findings, valid, 2, 0, 3, false, 60000, "fast", "deep", []string{"REVIEW.md"})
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
