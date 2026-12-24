package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// fxMeta 记录单次 fx Agent Loop 审查的运行遥测数据（用于日志与底栏说明）。
type fxMeta struct {
	Steps           int
	ToolCalls       int
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	WallSeconds     int
}

type fxEnvelope struct {
	Output      string `json:"output"`
	FinalOutput string `json:"final_output"`
	ExitCode    int    `json:"exit_code"`
	Error       string `json:"error"`
	Steps       int    `json:"steps"`
	ToolCalls   []any  `json:"tool_calls"`
	Usage       struct {
		InputTokens     *int `json:"input_tokens"`
		OutputTokens    *int `json:"output_tokens"`
		CacheReadTokens *int `json:"cache_read_tokens"`
	} `json:"usage"`
}

// fxParseError 表示 fx 进程已正常完成并返回文本，但审查结果不符合结构化 JSON 格式。
type fxParseError struct {
	RawText string
	Err     error
}

func (e *fxParseError) Error() string {
	return fmt.Sprintf("fx 返回结果不符合审查 JSON 格式: %v", e.Err)
}

func (e *fxParseError) Unwrap() error {
	return e.Err
}

// fxInlineDiffMaxBytes 控制直接内联进 prompt 的带行号 diff 上限（覆盖默认 60KB diff + [L行号] 标注开销），
// 避免模型额外花费多回合分页读取 pr.diff。
const fxInlineDiffMaxBytes = 80000

// fxSettingsJSON 生成隔离的 FX_HOME/settings.json，仅通过 env 引用 LLM Key，绝不落盘任何密钥值。
func fxSettingsJSON(cfg Config, model string) ([]byte, error) {
	meta := map[string]map[string]bool{
		model: {"supports_tool_use": true},
	}
	if cfg.LLMModelFast != "" {
		meta[cfg.LLMModelFast] = map[string]bool{"supports_tool_use": true}
	}
	provider := map[string]any{
		"protocol":       "openai-chat-completions",
		"base_url":       cfg.LLMAPIBase,
		"auth":           map[string]string{"type": "bearer", "env": "FX_LLM_API_KEY"},
		"model_metadata": meta,
	}
	if cfg.LLMModelFast != "" {
		provider["reviewer_model"] = cfg.LLMModelFast
	}
	settings := map[string]any{
		"providers": map[string]any{
			"review": provider,
		},
		// 仓库规则已由 bot 从 base 分支安全读取并注入 prompt，关闭 fx 自动加载避免双份规则与 PR 头改写规则。
		"context": false,
		// 只读审查无需在每回合暴露写入/联网工具 schema，降级为 on_demand 以减少每回合输入 token。
		"tool_placement": map[string]string{
			"edit_file":  "on_demand",
			"write_file": "on_demand",
			"web_fetch":  "on_demand",
		},
	}
	if cfg.FXMaxSteps > 0 {
		settings["max_agent_steps"] = cfg.FXMaxSteps
	}
	return json.MarshalIndent(settings, "", "  ")
}

// parseFXEnvelope 解析 `fx ask --json` 输出信封。
func parseFXEnvelope(stdout []byte) (string, fxMeta, error) {
	jsonStr, err := extractJSONObject(string(stdout))
	if err != nil {
		return "", fxMeta{}, fmt.Errorf("解析 fx JSON 输出失败: %w", err)
	}
	var env fxEnvelope
	if err := json.Unmarshal([]byte(jsonStr), &env); err != nil {
		return "", fxMeta{}, fmt.Errorf("反序列化 fx JSON 输出失败: %w", err)
	}
	meta := fxMeta{
		Steps:     env.Steps,
		ToolCalls: len(env.ToolCalls),
	}
	if env.Usage.InputTokens != nil {
		meta.InputTokens = *env.Usage.InputTokens
	}
	if env.Usage.OutputTokens != nil {
		meta.OutputTokens = *env.Usage.OutputTokens
	}
	if env.Usage.CacheReadTokens != nil {
		meta.CacheReadTokens = *env.Usage.CacheReadTokens
	}
	if env.ExitCode != 0 || env.Error != "" {
		return "", meta, fmt.Errorf("fx 审查退出异常（exit_code=%d, error=%s）", env.ExitCode, env.Error)
	}
	text := strings.TrimSpace(env.FinalOutput)
	if text == "" {
		text = strings.TrimSpace(env.Output)
	}
	if text == "" {
		return "", meta, errors.New("fx 返回空审查结果")
	}
	return text, meta, nil
}

// fxChildEnv 构造最小权限白名单环境变量，严格隔离 GitHub 令牌、私钥与宿主敏感 env。
func fxChildEnv(homeDir, fxHome, tmpDir, apiKey string) []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	shellVal := os.Getenv("SHELL")
	if shellVal == "" {
		shellVal = "/bin/sh"
	}
	return []string{
		"PATH=" + pathVal,
		"SHELL=" + shellVal,
		// fx 强制要求 FX_HOME 与 HOME 不是同一目录。
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"FX_HOME=" + fxHome,
		"FX_LLM_API_KEY=" + apiKey,
		"NO_COLOR=1",
		"TERM=dumb",
	}
}

func gitAuthEnv(cloneBase, token string) []string {
	env := []string{
		"PATH=" + envOr("PATH", "/usr/local/bin:/usr/bin:/bin"),
		"GIT_TERMINAL_PROMPT=0",
		"HOME=" + envOr("HOME", "/tmp"),
	}
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+strings.TrimRight(cloneBase, "/")+"/.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+basic,
		)
	}
	return env
}

func runGit(ctx context.Context, dir string, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return fmt.Errorf("git %s 失败: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, msg)
	}
	return nil
}

// clonePRReadOnly 使用单次内存凭据浅克隆 PR head 到隔离目录，完成后移除 remote 并设为只读。
func clonePRReadOnly(ctx context.Context, cloneBase, token, repo, baseRef string, prNumber int, workDir string) (string, error) {
	repoDir := filepath.Join(workDir, "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		return "", err
	}
	remoteURL := fmt.Sprintf("%s/%s.git", strings.TrimRight(cloneBase, "/"), repo)
	env := gitAuthEnv(cloneBase, token)

	if err := runGit(ctx, repoDir, env, "init", "-q"); err != nil {
		return "", err
	}
	if err := runGit(ctx, repoDir, env, "remote", "add", "origin", remoteURL); err != nil {
		return "", err
	}
	if baseRef != "" {
		_ = runGit(ctx, repoDir, env, "fetch", "-q", "--depth=1", "origin", fmt.Sprintf("refs/heads/%s:refs/remotes/origin/%s", baseRef, baseRef))
	}
	if err := runGit(ctx, repoDir, env, "fetch", "-q", "--depth=1", "origin", fmt.Sprintf("refs/pull/%d/head", prNumber)); err != nil {
		return "", err
	}
	if err := runGit(ctx, repoDir, env, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return "", err
	}
	// 彻底移除 remote 与任何潜在 git 配置残留。
	_ = runGit(ctx, repoDir, []string{"PATH=" + envOr("PATH", "/usr/local/bin:/usr/bin:/bin")}, "remote", "remove", "origin")

	// 将代码树设为只读，防止 Agent 误改仓库内容。
	_ = filepath.WalkDir(repoDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		_ = os.Chmod(p, info.Mode().Perm()&^0o222)
		return nil
	})
	return repoDir, nil
}

func unlockAndRemoveAll(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

func buildFXReviewPrompt(repo string, pr PR, keptFiles, skippedFiles []string, truncated bool, maxDiffChars, maxSteps int, diffFile, diffText, repoRules string, scope reviewScope) string {
	body := truncateUTF8(strings.TrimSpace(pr.Body), 2000)
	if body == "" {
		body = "（无）"
	}
	targetLo, targetHi := 3, 5
	if scope.Incremental {
		targetLo, targetHi = 2, 3
	}
	if maxSteps > 0 && maxSteps-2 < targetHi {
		targetHi = max(1, maxSteps-2)
		if targetLo > targetHi {
			targetLo = targetHi
		}
	}
	var budget string
	if targetLo == targetHi {
		budget = fmt.Sprintf("目标 %d 个回合内完成读取并直接输出最终 JSON", targetHi)
	} else {
		budget = fmt.Sprintf("目标 %d–%d 个回合内完成读取并直接输出最终 JSON", targetLo, targetHi)
	}
	if maxSteps > 0 {
		budget += fmt.Sprintf("（硬上限 %d 回合；触及上限会被强制终止并丢失结果，请务必提前收口，最后一回合严禁再调工具）", maxSteps)
	}

	var parts []string
	parts = append(parts,
		"你是一名极其克制的资深代码审查工程师，用简体中文输出结论。",
		"【严格约束】只做只读代码审查：禁止修改、创建或删除任何文件，禁止执行有副作用的命令。",
		fmt.Sprintf("仓库：%s#%d\nPR 标题：%s\nPR 描述：\n%s", repo, pr.Number, pr.Title, body),
	)
	if scope.Incremental {
		parts = append(parts, fmt.Sprintf(
			"【增量复审范围】本次仅审查 `%s..%s` 的新增提交变更（整个 PR 共 %d 个文件）；当前工作目录仍是 PR 最新 head 的完整只读源码树，可按需用 read_file / grep_files 查直接调用方。请重点核查增量改动是否引入新问题以及上轮问题是否已修闭环，不要反复重扫未改动的历史代码。",
			shortSHA(scope.PrevSHA), shortSHA(pr.Head.SHA), scope.FullFileCount,
		))
	} else {
		parts = append(parts, "当前工作目录是 PR head 只读源码树；请结合下方 diff（含 [L行号]）用 read_file / grep_files 沿直接调用链核实假设（状态流、并发/原子性、权限/安全边界、错误处理、资源与数据上限）。")
	}
	parts = append(parts,
		"【效率与回合预算】"+budget+"：\n- 在同一回合内并行批量调用多个 read_file / grep_files（每回合可并行 4–8 个），严禁每回合只调 1 个工具串行往返。\n- 同一文件最多读取一次，禁止重复读同一文件或已内联的 diff。\n- 只看改动 hunk 及其直接上下游定义/调用方；不扫无关测试或全仓漫游。\n- 一旦关键调用链核实完毕，立即停止探索并输出最终 JSON。",
		fmt.Sprintf("待审查文件（%d）：%s", len(keptFiles), strings.Join(limitList(keptFiles, 40), ", ")),
	)
	if len(skippedFiles) > 0 {
		parts = append(parts, fmt.Sprintf("已忽略锁文件/生成物（%d）：%s", len(skippedFiles), strings.Join(limitList(skippedFiles, 20), ", ")))
	}
	if truncated {
		parts = append(parts, fmt.Sprintf("注意：diff 超过 %d 字符已截断，请结合源码树核查完整变更。", maxDiffChars))
	}
	if scope.Incremental && strings.TrimSpace(scope.PriorFindings) != "" {
		parts = append(parts, "【上轮审查指出的问题（核实是否已修复；若仍未闭环可继续指出，已修好则无需重复）】\n"+scope.PriorFindings)
	}
	if repoRules != "" {
		parts = append(parts, "【仓库审查规则（来自 base 分支，必须遵守）】\n"+repoRules)
	}
	if diffFile == "" || len(diffText) <= fxInlineDiffMaxBytes {
		label := "【带 [L行号] 标记的 PR diff】"
		if scope.Incremental {
			label = fmt.Sprintf("【带 [L行号] 标记的增量 diff（%s..%s）】", shortSHA(scope.PrevSHA), shortSHA(pr.Head.SHA))
		}
		parts = append(parts, label+"\n```diff\n"+diffText+"\n```")
	} else {
		parts = append(parts, fmt.Sprintf("已将带 [L行号] 标记的 PR diff 保存到 `%s`，请先一次性读取该文件再展开审查。", diffFile))
	}
	parts = append(parts, `【准入标准 — 只报以下真实问题】
1. 编译/语法/类型/运行必挂错误（缺失导入、未定义引用、确定性 nil/空指针解引用、越界）。
2. 确定性逻辑 Bug、前后端状态不一致、并发竞态/丢更新/重复计费、资源或数据无界膨胀、静默吞错。
3. 安全漏洞（注入、越权、SSRF、绕过脱敏/Scrubber、硬编码凭据、内部错误原文回显）。
4. 明确的 CI/部署/容器配置回归或接口契约破坏。
5. 明确违反仓库 REVIEW.md / AGENTS.md / CLAUDE.md 的条款（必须在 rule_quote 引用规则原文）。

【误报黑名单 — 绝对不要报】
- 历史遗留问题（除非本次 diff 放大了它）。
- 看起来可疑但源码实际已正确处理的情况（必须先读源码证实再报）。
- 纯格式、缩进、个人命名偏好、无害注释或文档润色建议。
- linter / formatter 已能自动捕获的问题。
- 没有具体触发路径的猜测。

【行号与输出格式】
- path 使用仓库相对路径；line 与可选 start_line 严格取自 diff 文件中的 [L行号]（不要填 [DEL] 行号）。
- suggestion 仅在改动 <=5 行、单文件自包含且直接完整修复问题时填写替换代码，否则留空。
- 最终回复只输出标准 JSON 对象（严禁 JS // 注释、尾随逗号、额外说明文字或 Markdown 围栏）：
{"findings":[{"severity":"bug","path":"a/b.go","start_line":10,"line":12,"title":"18字内直击问题","summary":"1-2句核心结论与影响","details":"根因与调用链分析（可空）","example":"具体触发场景（可空）","fix":"修复建议（可空）","rule_quote":"命中规则原文（可空）","suggestion":""}]}
- 若未发现满足准入标准的问题，只输出：{"findings":[]}`)
	return strings.Join(parts, "\n\n")
}

// runFXReview 使用隔离的 fx Agent Loop 对 PR head 源码树执行只读深度审查。
func runFXReview(
	ctx context.Context,
	cfg Config,
	gitToken, repo string,
	pr PR,
	model string,
	ann annotatedDiff,
	keptFiles, skippedFiles []string,
	truncated bool,
	repoRules string,
	scope reviewScope,
) ([]reviewFinding, fxMeta, error) {
	workDir, err := os.MkdirTemp("", "pr-review-fx-*")
	if err != nil {
		return nil, fxMeta{}, err
	}
	defer unlockAndRemoveAll(workDir)

	homeDir := filepath.Join(workDir, "home")
	fxHome := filepath.Join(workDir, "fx-home")
	tmpDir := filepath.Join(workDir, "tmp")
	for _, d := range []string{homeDir, fxHome, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fxMeta{}, err
		}
	}
	settingsBytes, err := fxSettingsJSON(cfg, model)
	if err != nil {
		return nil, fxMeta{}, err
	}
	if err := os.WriteFile(filepath.Join(fxHome, "settings.json"), settingsBytes, 0o600); err != nil {
		return nil, fxMeta{}, err
	}

	diffFile := ""
	if len(ann.Text) > fxInlineDiffMaxBytes {
		diffFile = filepath.Join(workDir, "pr.diff")
		if err := os.WriteFile(diffFile, []byte(ann.Text), 0o400); err != nil {
			return nil, fxMeta{}, err
		}
	}

	cloneCtx, cloneCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cloneCancel()
	repoDir, err := clonePRReadOnly(cloneCtx, cfg.GitHubCloneBase, gitToken, repo, pr.Base.Ref, pr.Number, workDir)
	if err != nil {
		return nil, fxMeta{}, err
	}

	prompt := buildFXReviewPrompt(repo, pr, keptFiles, skippedFiles, truncated, cfg.LLMMaxDiffChars, cfg.FXMaxSteps, diffFile, ann.Text, repoRules, scope)
	fxCtx, fxCancel := context.WithTimeout(ctx, cfg.FXTimeout)
	defer fxCancel()

	start := time.Now()
	cmd := exec.CommandContext(fxCtx, cfg.FXBinary,
		"ask", "--json", "--no-save",
		"--provider", "review",
		"--model", model,
		"--permission-mode", "auto",
		"--timeout", strconv.Itoa(60),
	)
	cmd.Dir = repoDir
	cmd.Env = fxChildEnv(homeDir, fxHome, tmpDir, cfg.LLMAPIKey)
	// 通过 stdin 传入 prompt，避免大 diff 触及 Linux 单参数 ARG_MAX（128KB）限制。
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	wall := int(time.Since(start).Seconds())
	rawText, meta, parseErr := parseFXEnvelope(stdout.Bytes())
	meta.WallSeconds = wall
	if parseErr != nil {
		errTail := strings.TrimSpace(stderr.String())
		if len(errTail) > 400 {
			errTail = errTail[len(errTail)-400:]
		}
		if runErr != nil {
			if ctxErr := fxCtx.Err(); ctxErr != nil {
				return nil, meta, fmt.Errorf("fx 执行超时/取消(%v): %w; %v; %s", ctxErr, runErr, parseErr, errTail)
			}
			return nil, meta, fmt.Errorf("fx 执行失败: %w; %v; %s", runErr, parseErr, errTail)
		}
		return nil, meta, fmt.Errorf("%w; stderr=%s", parseErr, errTail)
	}
	if runErr != nil {
		return nil, meta, fmt.Errorf("fx 进程异常退出: %w", runErr)
	}
	findings, err := parseFindingsJSON(rawText)
	if err != nil {
		return nil, meta, &fxParseError{RawText: rawText, Err: err}
	}
	return findings, meta, nil
}
