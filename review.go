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

const repairFindingsSystemPrompt = `你是一名 JSON 格式修复工具。用户会给你一段代码审查模型的原始输出（可能包含额外说明、Markdown 围栏、JS 注释、尾随逗号或未加引号的键）。
请**严格只**把原文中已经明确指出的审查结论整理为合法 JSON，不要臆测、新增或删除问题；如果原文明确表示没有发现问题，输出 {"findings":[]}。
只输出标准 JSON 对象，不要附加任何说明文字或 Markdown 围栏：
{"findings":[{"severity":"bug","path":"a/b.go","start_line":10,"line":12,"title":"18字内直击问题","summary":"1-2句核心结论与影响","details":"根因分析（可空）","example":"具体触发场景（可空）","fix":"修复建议（可空）","rule_quote":"命中规则原文（可空）","suggestion":""}]}`

var (
	hunkHeaderRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)
	fencedCodeRe = regexp.MustCompile("(?s)```([a-zA-Z0-9_-]*)\\s*\\n(.*?)```")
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

// reviewScope 描述本次审查是全量 PR 审查还是针对上次已审提交的增量复审。
type reviewScope struct {
	Incremental   bool
	PrevSHA       string
	PriorFindings string
	FullFileCount int
}

// commitCompare 表示 GitHub Compare API（prevSHA...headSHA）的精简比对结果。
type commitCompare struct {
	Status     string
	AheadBy    int
	BehindBy   int
	TotalFiles int
	HasMerge   bool
	Diff       string
}

type githubDiffFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Patch            string `json:"patch"`
}

// formatFilesDiff 将 GitHub API 返回的逐文件 patch 列表拼接为标准 unified diff。
func formatFilesDiff(files []githubDiffFile) string {
	var out strings.Builder
	for _, f := range files {
		prev := f.PreviousFilename
		if prev == "" {
			prev = f.Filename
		}
		fmt.Fprintf(&out, "diff --git a/%s b/%s\n", prev, f.Filename)
		if f.Patch != "" {
			out.WriteString(f.Patch)
			if !strings.HasSuffix(f.Patch, "\n") {
				out.WriteByte('\n')
			}
		} else if f.Status != "" {
			fmt.Fprintf(&out, "# (%s: GitHub API 未返回文本 patch，可能为二进制或超大文件)\n", f.Status)
		}
	}
	return out.String()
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

// extractBalancedJSONObjects 扫描文本中的顶层平衡 {...} 对象（跳过字符串字面量及其转义）。
func extractBalancedJSONObjects(s string) []string {
	var objs []string
	depth := 0
	start := -1
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			if depth > 0 {
				inStr = true
			}
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					objs = append(objs, s[start:i+1])
					start = -1
				}
			}
		}
	}
	return objs
}

// stripJSONCommentsAndTrailingCommas 仅在字符串外剔除 JS //、/* */ 注释及 } / ] 前的尾随逗号。
func stripJSONCommentsAndTrailingCommas(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			b.WriteByte(c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			b.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				i += 2
				for i < len(s) && s[i] != '\n' {
					i++
				}
				if i < len(s) {
					b.WriteByte('\n')
				}
				continue
			}
			if s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++
				continue
			}
		}
		if c == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// extractJSONCandidates 按优先级（json 代码围栏 -> 其它代码围栏 -> 全文顶层对象，均倒序优先）收集候选 JSON 对象。
func extractJSONCandidates(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(cand string) {
		cand = strings.TrimSpace(cand)
		if cand == "" || seen[cand] {
			return
		}
		seen[cand] = true
		out = append(out, cand)
	}
	matches := fencedCodeRe.FindAllStringSubmatch(s, -1)
	for _, wantJSON := range []bool{true, false} {
		for i := len(matches) - 1; i >= 0; i-- {
			lang := strings.ToLower(strings.TrimSpace(matches[i][1]))
			isJSON := lang == "json" || lang == "jsonc"
			if isJSON != wantJSON {
				continue
			}
			objs := extractBalancedJSONObjects(matches[i][2])
			for j := len(objs) - 1; j >= 0; j-- {
				add(objs[j])
			}
		}
	}
	objs := extractBalancedJSONObjects(s)
	for j := len(objs) - 1; j >= 0; j-- {
		add(objs[j])
	}
	return out
}

// extractJSONObject 从模型或 fx 输出中提取最可靠的 JSON 对象（优先完整合法对象，兼容正文包裹的 Markdown 围栏）。
func extractJSONObject(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") && json.Valid([]byte(s)) {
		return s, nil
	}
	cands := extractJSONCandidates(s)
	if len(cands) == 0 {
		return "", errors.New("模型输出中未找到 JSON 对象")
	}
	for _, c := range cands {
		if json.Valid([]byte(c)) {
			return c, nil
		}
	}
	return cands[0], nil
}

// decodeReviewPayload 在候选 JSON 对象中查找包含 requiredKey 的对象并解码，先严格解析，失败时仅做注释与尾随逗号清洗。
func decodeReviewPayload(raw, requiredKey string, dst any) error {
	cands := extractJSONCandidates(raw)
	if len(cands) == 0 {
		return errors.New("模型输出中未找到 JSON 对象")
	}
	var lastErr error
	foundObjectWithoutKey := false
	for _, sanitize := range []bool{false, true} {
		for _, c := range cands {
			attempt := c
			if sanitize {
				cleaned := stripJSONCommentsAndTrailingCommas(c)
				if cleaned == c {
					continue
				}
				attempt = cleaned
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(attempt), &fields); err != nil {
				if lastErr == nil {
					lastErr = err
				}
				continue
			}
			if _, ok := fields[requiredKey]; !ok {
				foundObjectWithoutKey = true
				continue
			}
			if err := json.Unmarshal([]byte(attempt), dst); err != nil {
				lastErr = err
				continue
			}
			return nil
		}
	}
	if lastErr != nil {
		return lastErr
	}
	if foundObjectWithoutKey {
		return fmt.Errorf("JSON 对象缺少必需字段 %q", requiredKey)
	}
	return errors.New("模型输出中未找到 JSON 对象")
}

// repairFindingsJSON 调用一次无工具 LLM 将格式损坏的审查文本整理为标准 findings JSON（严禁静默吞错）。
func repairFindingsJSON(ctx context.Context, cfg Config, model, rawText string, llm llmFunc) ([]reviewFinding, error) {
	if llm == nil {
		return nil, errors.New("未配置 JSON 修复 LLM 客户端")
	}
	snippet := strings.TrimSpace(truncateUTF8(rawText, 24000))
	if snippet == "" {
		return nil, errors.New("待修复审查文本为空")
	}
	userPrompt := "请将以下审查模型原始输出整理为合法 JSON：\n\n" + snippet
	repaired, err := llm(ctx, cfg, model, repairFindingsSystemPrompt, userPrompt)
	if err != nil {
		return nil, fmt.Errorf("JSON 修复调用失败: %w", err)
	}
	findings, err := parseFindingsJSON(repaired)
	if err != nil {
		return nil, fmt.Errorf("JSON 修复结果仍无效: %w", err)
	}
	return findings, nil
}

// parseFindingsJSON 解析初审模型输出的结构化问题清单。
func parseFindingsJSON(raw string) ([]reviewFinding, error) {
	var parsed struct {
		Findings []reviewFinding `json:"findings"`
	}
	if err := decodeReviewPayload(raw, "findings", &parsed); err != nil {
		if err.Error() == "模型输出中未找到 JSON 对象" {
			return nil, err
		}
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
	var parsed struct {
		Results []struct {
			Index  int    `json:"index"`
			Keep   bool   `json:"keep"`
			Reason string `json:"reason"`
		} `json:"results"`
	}
	if err := decodeReviewPayload(raw, "results", &parsed); err != nil {
		if err.Error() == "模型输出中未找到 JSON 对象" {
			return nil, err
		}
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
	prevSHA string,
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

	commitMeta := fmt.Sprintf("commit `%s`", shortSHA(commitSHA))
	if prevSHA != "" {
		commitMeta = fmt.Sprintf("commit `%s`（增量 `%s..%s`）", shortSHA(commitSHA), shortSHA(prevSHA), shortSHA(commitSHA))
	}
	meta := fmt.Sprintf("%s · 已审查 %d 个文件", commitMeta, keptCount)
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

func buildCleanCommentBody(model, sha string, keptCount, skippedCount int, truncated bool, maxDiffChars int, loadedRules []string, prevSHA string) string {
	commitMeta := fmt.Sprintf("commit `%s`", shortSHA(sha))
	if prevSHA != "" {
		commitMeta = fmt.Sprintf("commit `%s`（增量 `%s..%s`）", shortSHA(sha), shortSHA(prevSHA), shortSHA(sha))
	}
	meta := fmt.Sprintf("%s · 已审查 %d 个文件", commitMeta, keptCount)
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

// compareCommits 调用 GitHub Compare API 对比 prevSHA...headSHA，用于同 PR 追加提交的增量复审。
func (g *githubClient) compareCommits(ctx context.Context, repo, baseSHA, headSHA string) (commitCompare, error) {
	rel := fmt.Sprintf("repos/%s/compare/%s...%s", repo, url.PathEscape(baseSHA), url.PathEscape(headSHA))
	raw, err := g.do(ctx, http.MethodGet, rel, "application/vnd.github+json", nil)
	if err != nil {
		return commitCompare{}, err
	}
	var resp struct {
		Status   string `json:"status"`
		AheadBy  int    `json:"ahead_by"`
		BehindBy int    `json:"behind_by"`
		Commits  []struct {
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		} `json:"commits"`
		Files []githubDiffFile `json:"files"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return commitCompare{}, fmt.Errorf("解析 Compare 响应失败: %w", err)
	}
	hasMerge := false
	for _, c := range resp.Commits {
		if len(c.Parents) > 1 {
			hasMerge = true
			break
		}
	}
	return commitCompare{
		Status:     resp.Status,
		AheadBy:    resp.AheadBy,
		BehindBy:   resp.BehindBy,
		TotalFiles: len(resp.Files),
		HasMerge:   hasMerge,
		Diff:       formatFilesDiff(resp.Files),
	}, nil
}

// stripInlineFindingDigest 从行内评论正文中提取精简的标题与结论摘要，去掉折叠详情与 suggestion 块。
func stripInlineFindingDigest(body string) string {
	s := strings.ReplaceAll(body, commentMarker, "")
	for _, cut := range []string{"<details>", "```suggestion"} {
		if idx := strings.Index(s, cut); idx >= 0 {
			s = s[:idx]
		}
	}
	var lines []string
	for _, ln := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			lines = append(lines, t)
		}
	}
	return strings.Join(lines, " — ")
}

// stripUnanchoredReviewBody 从 review 顶层正文中提取未锚定的问题段落（去掉标记、首行汇总与底栏 <sub>）。
func stripUnanchoredReviewBody(body string) string {
	s := strings.ReplaceAll(body, commentMarker, "")
	if idx := strings.LastIndex(s, "<sub>"); idx >= 0 {
		s = s[:idx]
	}
	var lines []string
	for _, ln := range strings.Split(s, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "**PR-Review-Bot**") {
			continue
		}
		lines = append(lines, t)
	}
	return strings.Join(lines, "\n")
}

// getLastBotReviewSummary 读取上轮匹配 prevSHA 的 bot 审查问题摘要（供增量复审核对是否已修复；出错时返回空串不阻塞审查）。
func (g *githubClient) getLastBotReviewSummary(ctx context.Context, repo string, number int, prevSHA string) string {
	if prevSHA == "" {
		return ""
	}
	var lastID int64
	var lastBody string
	for page := 1; page <= 5; page++ {
		raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=100&page=%d", repo, number, page), "application/vnd.github+json", nil)
		if err != nil {
			logLine("读取 %s#%d 历史审查记录失败（忽略）: %v", repo, number, err)
			return ""
		}
		var reviews []struct {
			ID       int64  `json:"id"`
			CommitID string `json:"commit_id"`
			Body     string `json:"body"`
		}
		if err := json.Unmarshal(raw, &reviews); err != nil {
			return ""
		}
		if len(reviews) == 0 {
			break
		}
		for _, r := range reviews {
			if strings.Contains(r.Body, commentMarker) && r.CommitID == prevSHA {
				lastID = r.ID
				lastBody = r.Body
			}
		}
		if len(reviews) < 100 {
			break
		}
	}
	if lastID == 0 {
		return ""
	}

	var items []string
	if unanchored := stripUnanchoredReviewBody(lastBody); unanchored != "" {
		items = append(items, unanchored)
	}
	for page := 1; page <= 5; page++ {
		raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls/%d/comments?per_page=100&page=%d", repo, number, page), "application/vnd.github+json", nil)
		if err != nil {
			logLine("读取 %s#%d 历史行内评论失败（忽略）: %v", repo, number, err)
			break
		}
		var comments []struct {
			ReviewID     int64  `json:"pull_request_review_id"`
			Path         string `json:"path"`
			Line         *int   `json:"line"`
			OriginalLine *int   `json:"original_line"`
			Body         string `json:"body"`
		}
		if err := json.Unmarshal(raw, &comments); err != nil {
			break
		}
		if len(comments) == 0 {
			break
		}
		for _, c := range comments {
			if c.ReviewID != lastID || !strings.Contains(c.Body, commentMarker) {
				continue
			}
			lineNo := 0
			if c.Line != nil && *c.Line > 0 {
				lineNo = *c.Line
			} else if c.OriginalLine != nil && *c.OriginalLine > 0 {
				lineNo = *c.OriginalLine
			}
			digest := stripInlineFindingDigest(c.Body)
			if digest == "" {
				continue
			}
			loc := c.Path
			if lineNo > 0 {
				loc = fmt.Sprintf("%s:%d", c.Path, lineNo)
			}
			items = append(items, fmt.Sprintf("- `%s` %s", loc, digest))
		}
		if len(comments) < 100 {
			break
		}
	}
	if len(items) == 0 {
		return ""
	}
	summary := strings.Join(items, "\n")
	if len(summary) > 3000 {
		summary = truncateUTF8(summary, 3000) + "\n...（上轮问题列表已截断）"
	}
	return summary
}

func formatDryRunReview(req pullReviewRequest) string {
	var b strings.Builder
	b.WriteString(req.Body)
	for _, c := range req.Comments {
		fmt.Fprintf(&b, "\n\n---\n[%s:%d]\n%s", c.Path, c.Line, c.Body)
	}
	return b.String()
}
