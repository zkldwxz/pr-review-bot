package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ocrComment 对应 Open Code Review `ocr review --format json` 输出中的单条评审评论。
type ocrComment struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// ocrReviewResult 对应 Open Code Review `ocr review --format json` 顶层结构（仅保留自动审批所需字段）。
type ocrReviewResult struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	LLM     struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	} `json:"llm"`
	Summary *struct {
		FilesReviewed int    `json:"files_reviewed"`
		Comments      int    `json:"comments"`
		TotalTokens   int    `json:"total_tokens"`
		Elapsed       string `json:"elapsed"`
	} `json:"summary"`
	Comments []ocrComment `json:"comments"`
	Warnings []any        `json:"warnings"`
}

// ocrMeta 记录单次 OCR fix 提交复审的运行遥测数据。
type ocrMeta struct {
	Provider    string
	Model       string
	Files       int
	Tokens      int
	WallSeconds int
}

// ocrChildEnv 构造最小权限白名单环境变量，隔离 GitHub 令牌与私钥，仅暴露 OCR 所需的 LLM 配置。
func ocrChildEnv(cfg Config, homeDir, tmpDir, ocrHome string) []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	return []string{
		"PATH=" + pathVal,
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"OCR_HOME=" + ocrHome,
		"OCR_LLM_URL=" + cfg.OCRAPIBase,
		"OCR_LLM_TOKEN=" + cfg.OCRAPIKey,
		"OCR_LLM_MODEL=" + cfg.OCRModel,
		"OCR_LLM_PROTOCOL=openai",
		"OCR_LANGUAGE=Chinese",
		"GIT_TERMINAL_PROMPT=0",
		"NO_COLOR=1",
		"TERM=dumb",
	}
}

func gitCommitExists(ctx context.Context, dir string, env []string, sha string) bool {
	cmd := exec.CommandContext(ctx, "git", "cat-file", "-e", sha+"^{commit}")
	cmd.Dir = dir
	cmd.Env = env
	return cmd.Run() == nil
}

// clonePRRangeReadOnly 克隆 PR head 到隔离目录并保留 prevSHA 历史，供 OCR 按 prevSHA..headSHA 区间复审。
func clonePRRangeReadOnly(ctx context.Context, cloneBase, token, repo string, prNumber int, prevSHA string, aheadBy int, workDir string) (string, error) {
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
	depth := aheadBy + 2
	if depth < 2 {
		depth = 2
	}
	refSpec := fmt.Sprintf("refs/pull/%d/head", prNumber)
	if err := runGit(ctx, repoDir, env, "fetch", "-q", fmt.Sprintf("--depth=%d", depth), "origin", refSpec); err != nil {
		return "", err
	}
	if err := runGit(ctx, repoDir, env, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return "", err
	}
	// 浅克隆深度不足时逐步加深，确保 prevSHA 与 head 存在共同历史（merge-base 可用）。
	for i := 0; i < 4 && !gitCommitExists(ctx, repoDir, env, prevSHA); i++ {
		if err := runGit(ctx, repoDir, env, "fetch", "-q", "--deepen=25", "origin", refSpec); err != nil {
			break
		}
	}
	if !gitCommitExists(ctx, repoDir, env, prevSHA) {
		return "", fmt.Errorf("克隆仓库缺少上次已审提交 %s", shortSHA(prevSHA))
	}
	if err := runGit(ctx, repoDir, env, "merge-base", "--is-ancestor", prevSHA, "HEAD"); err != nil {
		return "", fmt.Errorf("上次已审提交 %s 不是当前 head 的祖先（可能已变基）", shortSHA(prevSHA))
	}
	// 彻底移除 remote 与任何潜在 git 配置残留。
	_ = runGit(ctx, repoDir, []string{"PATH=" + envOr("PATH", "/usr/local/bin:/usr/bin:/bin")}, "remote", "remove", "origin")

	// 将代码树设为只读，防止 OCR 审查期间误改仓库内容。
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

// runOCRFixReview 用 Open Code Review 复审上一次审查发现遗留问题后的修复提交（prevSHA..headSHA）。
func runOCRFixReview(ctx context.Context, cfg Config, gitToken, repo string, pr PR, prevSHA string, aheadBy int, priorFindings string) (ocrReviewResult, ocrMeta, error) {
	workDir, err := os.MkdirTemp("", "pr-review-ocr-*")
	if err != nil {
		return ocrReviewResult{}, ocrMeta{}, err
	}
	defer unlockAndRemoveAll(workDir)

	homeDir := filepath.Join(workDir, "home")
	tmpDir := filepath.Join(workDir, "tmp")
	ocrHome := cfg.OCRHome
	if ocrHome == "" {
		ocrHome = filepath.Join(workDir, "ocr-home")
	}
	for _, d := range []string{homeDir, tmpDir, ocrHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return ocrReviewResult{}, ocrMeta{}, err
		}
	}

	cloneCtx, cloneCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cloneCancel()
	repoDir, err := clonePRRangeReadOnly(cloneCtx, cfg.GitHubCloneBase, gitToken, repo, pr.Number, prevSHA, aheadBy, workDir)
	if err != nil {
		return ocrReviewResult{}, ocrMeta{}, err
	}

	background := fmt.Sprintf("这是 PR 的修复提交复审（fix commit）：上一轮审查在提交 %s 发现了以下问题，请核查本次增量改动（%s..%s）是否已修复这些问题，并检查是否引入新的问题：\n%s",
		shortSHA(prevSHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA), priorFindings)

	timeoutMin := int(cfg.OCRTimeout / time.Minute)
	if timeoutMin < 1 {
		timeoutMin = 1
	}
	args := []string{
		"review",
		"--repo", repoDir,
		"--from", prevSHA,
		"--to", pr.Head.SHA,
		"--format", "json",
		"--audience", "agent",
		"--background", background,
		"--timeout", strconv.Itoa(timeoutMin),
	}
	if strings.TrimSpace(cfg.OCREffort) != "" {
		args = append(args, "--effort", strings.TrimSpace(cfg.OCREffort))
	}

	ocrCtx, ocrCancel := context.WithTimeout(ctx, cfg.OCRTimeout)
	defer ocrCancel()
	start := time.Now()
	cmd := exec.CommandContext(ocrCtx, cfg.OCRBinary, args...)
	cmd.Dir = repoDir
	cmd.Env = ocrChildEnv(cfg, homeDir, tmpDir, ocrHome)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	wall := int(time.Since(start).Seconds())

	var result ocrReviewResult
	parseErr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &result)
	meta := ocrMeta{
		Provider:    result.LLM.Provider,
		Model:       result.LLM.Model,
		WallSeconds: wall,
	}
	if result.Summary != nil {
		meta.Files = result.Summary.FilesReviewed
		meta.Tokens = result.Summary.TotalTokens
	}
	if parseErr != nil {
		errTail := strings.TrimSpace(stderr.String())
		if len(errTail) > 400 {
			errTail = errTail[len(errTail)-400:]
		}
		if runErr != nil {
			if ctxErr := ocrCtx.Err(); ctxErr != nil {
				return result, meta, fmt.Errorf("ocr 执行超时/取消(%v): %w; %s", ctxErr, runErr, errTail)
			}
			return result, meta, fmt.Errorf("ocr 执行失败: %w; %s", runErr, errTail)
		}
		return result, meta, fmt.Errorf("解析 ocr JSON 输出失败: %w; stderr=%s", parseErr, errTail)
	}
	if runErr != nil {
		return result, meta, fmt.Errorf("ocr 进程异常退出: %w", runErr)
	}
	return result, meta, nil
}
