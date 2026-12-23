package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	hunkHeaderRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)
	repoRuleFile = []string{"REVIEW.md", ".github/REVIEW.md", "AGENTS.md", "CLAUDE.md"}
)

const verifierSystemPrompt = `你是一名极其克制的资深代码审查复核工程师。你的唯一职责是**剔除初审误报**，确保留下的每一条评论都值得资深工程师真正拦下或认真处理。

对每条候选问题，严格对照 PR 标题、描述、仓库规则（如有）和带 [L行号] 的 diff 逐条核查：
1. 若问题依赖 diff 之外看不到的上下文臆测、属于"理论可能但无具体触发路径"，判定 keep=false。
2. 若问题属于代码风格、命名偏好、历史遗留、linter 可捕获问题、无害注释/文档细节，判定 keep=false。
3. 若代码实际上已经正确处理了该情况，或引用了不存在的行号/错误前提，判定 keep=false。
4. 若是基于 REVIEW.md / AGENTS.md / CLAUDE.md 的违规，必须能在规则文本中找到明确对应条款，否则判定 keep=false。
5. 仅当触发场景清晰、影响真实且定位准确时，判定 keep=true。

只输出合法 JSON，不要输出任何额外说明或 Markdown 代码块：
{"results":[{"index":0,"keep":true,"reason":"简短中文依据"}]}`

// reviewFinding 表示单条结构化代码审查问题（Devin 风行内评论数据模型）。
type reviewFinding struct {
	Severity   string `json:"severity"` // "bug" | "warning"
	Path       string `json:"path"`
	StartLine  int    `json:"start_line,omitempty"`
	Line       int    `json:"line"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	Details    string `json:"details,omitempty"`
	Example    string `json:"example,omitempty"`
	Fix        string `json:"fix,omitempty"`
	RuleQuote  string `json:"rule_quote,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

// inlineReviewComment 对应 GitHub Pull Request Review API 的行内评论条目。
type inlineReviewComment struct {
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`
	Body      string `json:"body"`
}

// pullReviewRequest 对应 POST /repos/{owner}/{repo}/pulls/{number}/reviews 请求体。
type pullReviewRequest struct {
	CommitID string                `json:"commit_id,omitempty"`
	Event    string                `json:"event"`
	Body     string                `json:"body"`
	Comments []inlineReviewComment `json:"comments,omitempty"`
}

// annotatedDiff 保存带 [L行号] 标记的 diff 文本，以及各文件合法的右侧行号集合。
type annotatedDiff struct {
	Text            string
	ValidRightLines map[string]map[int]bool
}

// annotateDiff 为 unified diff 的右侧新增/上下文行补充 [L行号]，避免模型数错行号。
func annotateDiff(filtered string) annotatedDiff {
	lines := strings.Split(filtered, "\n")
	var out strings.Builder
	valid := make(map[string]map[int]bool)

	curFile := ""
	newLine := 0
	inHunk := false

	for i, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			inHunk = false
			newLine = 0
			if m := diffHeaderRe.FindStringSubmatch(line); m != nil {
				curFile = normalizeFindingPath(m[2])
				if valid[curFile] == nil {
					valid[curFile] = make(map[int]bool)
				}
			}
			out.WriteString(line)
		} else if m := hunkHeaderRe.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1])
			if err == nil {
				newLine = n
				inHunk = true
			}
			out.WriteString(line)
		} else if inHunk && curFile != "" && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			fmt.Fprintf(&out, "[L%d] %s", newLine, line)
			valid[curFile][newLine] = true
			newLine++
		} else if inHunk && curFile != "" && strings.HasPrefix(line, " ") {
			fmt.Fprintf(&out, "[L%d] %s", newLine, line)
			valid[curFile][newLine] = true
			newLine++
		} else if inHunk && strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			out.WriteString("[DEL] ")
			out.WriteString(line)
		} else {
			out.WriteString(line)
		}
		if i < len(lines)-1 {
			out.WriteByte('\n')
		}
	}
	return annotatedDiff{Text: out.String(), ValidRightLines: valid}
}

func normalizeFindingPath(p string) string {
	return strings.TrimPrefix(strings.TrimSpace(p), "./")
}

// extractJSONObject 从模型输出中提取最外层 JSON 对象，兼容可选的 Markdown 代码围栏。
func extractJSONObject(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return "", errors.New("模型输出中未找到 JSON 对象")
	}
	return s[start : end+1], nil
}

// parseFindingsJSON 解析初审模型输出的结构化问题清单。
func parseFindingsJSON(raw string) ([]reviewFinding, error) {
	jsonStr, err := extractJSONObject(raw)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Findings []reviewFinding `json:"findings"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		return nil, fmt.Errorf("解析审查 JSON 失败: %w", err)
	}
	out := make([]reviewFinding, 0, len(parsed.Findings))
	for _, f := range parsed.Findings {
		f.Path = normalizeFindingPath(f.Path)
		f.Title = strings.TrimSpace(f.Title)
		f.Summary = strings.TrimSpace(f.Summary)
		f.Details = strings.TrimSpace(f.Details)
		f.Example = strings.TrimSpace(f.Example)
		f.Fix = strings.TrimSpace(f.Fix)
		f.RuleQuote = strings.TrimSpace(f.RuleQuote)
		f.Suggestion = strings.Trim(f.Suggestion, "\r\n")
		sev := strings.ToLower(strings.TrimSpace(f.Severity))
		if sev == "bug" || sev == "critical" || sev == "error" {
			f.Severity = "bug"
		} else {
			f.Severity = "warning"
		}
		if f.Title == "" && f.Summary == "" {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// parseVerifyJSON 解析二次复核结果，返回保留的候选问题。
func parseVerifyJSON(raw string, candidates []reviewFinding) ([]reviewFinding, error) {
	jsonStr, err := extractJSONObject(raw)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			Index  int    `json:"index"`
			Keep   bool   `json:"keep"`
			Reason string `json:"reason"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		return nil, fmt.Errorf("解析复核 JSON 失败: %w", err)
	}
	keepMap := make(map[int]bool, len(parsed.Results))
	for _, r := range parsed.Results {
		keepMap[r.Index] = r.Keep
	}
	kept := make([]reviewFinding, 0, len(candidates))
	for i, f := range candidates {
		if keepMap[i] {
			kept = append(kept, f)
		}
	}
	return kept, nil
}

func severityBadge(sev string) string {
	if sev == "bug" {
		return "🔴"
	}
	return "🟡"
}

// formatInlineFinding 将单条问题渲染为 Devin 风格行内评论（标题 + 结论 + 折叠详情 + 可选 suggestion）。
func formatInlineFinding(f reviewFinding) string {
	var b strings.Builder
	b.WriteString(commentMarker)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "%s **%s**", severityBadge(f.Severity), f.Title)
	if f.Summary != "" {
		b.WriteString("\n\n")
		b.WriteString(f.Summary)
	}

	var details []string
	if f.Details != "" {
		details = append(details, f.Details)
	}
	if f.Example != "" {
		details = append(details, "**触发场景：** "+f.Example)
	}
	if f.Fix != "" {
		details = append(details, "**修复建议：** "+f.Fix)
	}
	if f.RuleQuote != "" {
		details = append(details, "**命中规则：** `"+strings.ReplaceAll(f.RuleQuote, "`", "'")+"`")
	}
	if len(details) > 0 {
		b.WriteString("\n\n<details>\n<summary>详情与修复建议</summary>\n\n")
		b.WriteString(strings.Join(details, "\n\n"))
		b.WriteString("\n\n</details>")
	}

	if canEmitSuggestion(f.Suggestion) {
		b.WriteString("\n\n```suggestion\n")
		b.WriteString(f.Suggestion)
		b.WriteString("\n```")
	}
	return b.String()
}

func canEmitSuggestion(s string) bool {
	if s == "" || strings.Contains(s, "```") {
		return false
	}
	return strings.Count(s, "\n")+1 <= 5
}

// buildReviewPayload 按行号校验结果拆分行内评论与兜底汇总段落。
func buildReviewPayload(
	commitSHA string,
	findings []reviewFinding,
	validRightLines map[string]map[int]bool,
	keptCount, skippedCount, rawCount int,
	truncated bool,
	maxDiffChars int,
	fastModel, verifyModel string,
	loadedRules []string,
) pullReviewRequest {
	inline := make([]inlineReviewComment, 0, len(findings))
	var unanchored []reviewFinding

	for _, f := range findings {
		lines := validRightLines[f.Path]
		if lines != nil && f.Line > 0 && lines[f.Line] {
			c := inlineReviewComment{
				Path: f.Path,
				Line: f.Line,
				Side: "RIGHT",
				Body: formatInlineFinding(f),
			}
			if f.StartLine > 0 && f.StartLine < f.Line && lines[f.StartLine] {
				c.StartLine = f.StartLine
				c.StartSide = "RIGHT"
			}
			inline = append(inline, c)
		} else {
			unanchored = append(unanchored, f)
		}
	}

	var body strings.Builder
	body.WriteString(commentMarker)
	fmt.Fprintf(&body, "\n**PR-Review-Bot** 发现 **%d** 个潜在问题。", len(findings))

	if len(unanchored) > 0 {
		body.WriteString("\n")
		for _, f := range unanchored {
			loc := f.Path
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
			}
			fmt.Fprintf(&body, "\n%s **%s**（`%s`）\n\n%s\n", severityBadge(f.Severity), f.Title, loc, f.Summary)
			if f.Fix != "" {
				fmt.Fprintf(&body, "\n**修复建议：** %s\n", f.Fix)
			}
		}
	}

	meta := fmt.Sprintf("commit `%s` · 已审查 %d 个文件", shortSHA(commitSHA), keptCount)
	if skippedCount > 0 {
		meta += fmt.Sprintf("，忽略 %d 个锁文件/生成物", skippedCount)
	}
	if truncated {
		meta += fmt.Sprintf("，diff 截断至 %d 字符", maxDiffChars)
	}
	if verifyModel != "" && rawCount != len(findings) {
		meta += fmt.Sprintf(" · 初审 %d → 复核保留 %d", rawCount, len(findings))
	} else if verifyModel != "" {
		meta += fmt.Sprintf(" · 复核 `%s`", verifyModel)
	}
	meta += fmt.Sprintf(" · `%s`", fastModel)
	if len(loadedRules) > 0 {
		meta += fmt.Sprintf(" · 规则 `%s`", strings.Join(loadedRules, ", "))
	}
	fmt.Fprintf(&body, "\n\n<sub>%s</sub>", meta)

	return pullReviewRequest{
		CommitID: commitSHA,
		Event:    "COMMENT",
		Body:     body.String(),
		Comments: inline,
	}
}

func buildCleanCommentBody(model, sha string, keptCount, skippedCount int, truncated bool, maxDiffChars int, loadedRules []string) string {
	meta := fmt.Sprintf("commit `%s` · 已审查 %d 个文件", shortSHA(sha), keptCount)
	if skippedCount > 0 {
		meta += fmt.Sprintf("，忽略 %d 个锁文件/生成物", skippedCount)
	}
	if truncated {
		meta += fmt.Sprintf("，diff 截断至 %d 字符", maxDiffChars)
	}
	meta += fmt.Sprintf(" · `%s`", model)
	if len(loadedRules) > 0 {
		meta += fmt.Sprintf(" · 规则 `%s`", strings.Join(loadedRules, ", "))
	}
	return fmt.Sprintf("%s\n**PR-Review-Bot** 未发现明显问题。\n\n<sub>%s</sub>", commentMarker, meta)
}

func sortAndCapFindings(findings []reviewFinding, limit int) []reviewFinding {
	bugs := make([]reviewFinding, 0, len(findings))
	warns := make([]reviewFinding, 0, len(findings))
	for _, f := range findings {
		if f.Severity == "bug" {
			bugs = append(bugs, f)
		} else {
			warns = append(warns, f)
		}
	}
	out := append(bugs, warns...)
	if limit > 0 && len(out) > limit {
		return out[:limit]
	}
	return out
}

// getRepoRules 读取仓库 base 分支上的 REVIEW.md / .github/REVIEW.md / AGENTS.md / CLAUDE.md。
func (g *githubClient) getRepoRules(ctx context.Context, repo, ref string) (string, []string) {
	const maxTotal = 12000
	var sections []string
	var loaded []string
	used := 0
	for _, p := range repoRuleFile {
		if used >= maxTotal {
			break
		}
		rel := fmt.Sprintf("repos/%s/contents/%s", repo, p)
		if ref != "" {
			rel += "?ref=" + url.QueryEscape(ref)
		}
		raw, err := g.do(ctx, http.MethodGet, rel, "application/vnd.github.raw", nil)
		if err != nil {
			msg := err.Error()
			if strings.Contains(msg, "HTTP 404") {
				continue
			}
			if strings.Contains(msg, "HTTP 403") {
				logLine("%s 未授予 Contents: Read 权限，跳过读取仓库规则文件（%s）", repo, p)
				return "", nil
			}
			logLine("读取 %s/%s 失败（忽略）: %v", repo, p, err)
			continue
		}
		text := strings.TrimSpace(string(raw))
		if text == "" {
			continue
		}
		remain := maxTotal - used
		if len(text) > remain {
			text = truncateUTF8(text, remain) + "\n...（规则过长已截断）"
		}
		sections = append(sections, fmt.Sprintf("### %s\n%s", p, text))
		loaded = append(loaded, p)
		used += len(text)
	}
	return strings.Join(sections, "\n\n"), loaded
}

// truncateUTF8 按字节上限安全截断字符串，保证不劈断多字节 UTF-8 字符（避免 fx 报 InvalidPromptText）。
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (g *githubClient) createPRReview(ctx context.Context, repo string, number int, req pullReviewRequest) (string, error) {
	raw, err := g.do(ctx, http.MethodPost, fmt.Sprintf("repos/%s/pulls/%d/reviews", repo, number), "application/vnd.github+json", req)
	if err != nil {
		return "", err
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(raw, &resp); err == nil && resp.ID != 0 {
		return fmt.Sprintf("review:%d(inline:%d)", resp.ID, len(req.Comments)), nil
	}
	return fmt.Sprintf("review(inline:%d)", len(req.Comments)), nil
}

func formatDryRunReview(req pullReviewRequest) string {
	var b strings.Builder
	b.WriteString(req.Body)
	for _, c := range req.Comments {
		fmt.Fprintf(&b, "\n\n---\n[%s:%d]\n%s", c.Path, c.Line, c.Body)
	}
	return b.String()
}
