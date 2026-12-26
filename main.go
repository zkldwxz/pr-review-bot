// Command pr-review-bot 轻量自托管 GitHub PR 自动代码审查机器人（轮询模式，零第三方依赖）。
package main

import (
	"bytes"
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
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const commentMarker = "<!-- pr-review-bot -->"

const defaultSystemPrompt = `你是一名极其克制的资深代码审查工程师，用简体中文输出高信噪比结论。

【准入标准 — 只报以下真实问题】
1. 编译/语法/类型/运行必挂错误（缺失导入、未定义引用、确定性 nil/空指针解引用、越界）。
2. 确定性逻辑 Bug、边界条件错位、并发竞态/死锁、资源泄漏、静默吞错导致故障被掩盖。
3. 安全漏洞（注入、越权、SSRF、硬编码凭据、敏感信息泄露/日志回显）。
4. 明确的 CI/部署/容器配置回归或接口契约破坏。
5. 明确违反仓库 REVIEW.md / AGENTS.md / CLAUDE.md 的条款（必须在 rule_quote 引用规则原文）。

【误报黑名单 — 绝对不要报】
- 历史遗留问题（除非本次 diff 放大了它）。
- 看起来可疑但实际上已正确处理的代码。
- 纯格式、缩进、个人命名偏好、无害注释或文档润色建议。
- linter / formatter 已能自动捕获的问题。
- 没有具体触发路径的"理论可能"猜测，或依赖 diff 之外看不到的上下文臆测。
- 代码中已通过注释/ignore 明确抑制的问题。
- 不要凑字数：禁止输出"仅供参考""非阻塞性观察""说明：语法正确"等废话。

【行号与输出格式】
- diff 的右侧新增行和上下文行已标注 [L行号]；path 使用仓库相对路径，line 与可选 start_line 必须严格取自 [L行号]（不要填 [DEL] 行号）。
- suggestion 仅在改动 <=5 行、单文件自包含且直接完整修复问题时填写替换代码，否则留空。
- 严格只输出合法 JSON 对象，不要附加任何说明文字或 Markdown 围栏：
{"findings":[{"severity":"bug","path":"a/b.go","start_line":10,"line":12,"title":"18字内直击问题","summary":"1-2句核心结论与影响","details":"根因分析（可空）","example":"具体触发场景（可空）","fix":"修复建议（可空）","rule_quote":"命中规则原文（可空）","suggestion":""}]}
- 若未发现满足准入标准的问题，只输出：{"findings":[]}`

var skipBasenames = map[string]bool{
	"package-lock.json": true,
	"bun.lock":          true,
	"bun.lockb":         true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"go.sum":            true,
	"Cargo.lock":        true,
	"uv.lock":           true,
	"poetry.lock":       true,
}

var skipSuffixes = []string{
	".min.js", ".min.css", ".map",
	".svg", ".png", ".jpg", ".jpeg", ".webp", ".gif", ".ico",
	".pdf", ".woff", ".woff2",
}

var skipPathParts = []string{"/dist/", "/build/", "/node_modules/", "/vendor/"}

var (
	diffHeaderRe = regexp.MustCompile(`(?m)^diff --git a/(.+?) b/(.+?)$`)
	prRefRe      = regexp.MustCompile(`^([^/\s]+/[^#\s]+)#(\d+)$`)
)

// Config 保存全部运行时配置，均由环境变量或 CLI 参数注入。
type Config struct {
	GitHubToken             string
	GitHubAppID             string
	GitHubAppInstallationID string
	GitHubAppPrivateKey     *rsa.PrivateKey
	GitHubOwner             string
	GitHubAPIBase           string
	GitHubCloneBase         string
	AllowedRepos            map[string]bool
	IgnoreRepos             map[string]bool
	AllowForks              bool
	ReviewDrafts            bool
	ReviewExistingOnStart   bool
	PollInterval            time.Duration
	MaxReviewsPerPoll       int
	StatePath               string

	ReviewEngine      string // "llm" | "fx"
	FXBinary          string
	FXTimeout         time.Duration
	FXMinDiffChars    int
	FXMaxSteps        int
	LLMAPIBase        string
	LLMAPIKey         string
	LLMModelFast      string
	LLMModelDeep      string
	LLMModelVerify    string
	LLMModelFallback  string
	LLMDeepThreshold  int
	LLMMaxDiffChars   int
	LLMSendSampling   bool
	LLMTimeout        time.Duration
	ReviewVerifyPass  bool
	IncrementalReview bool
	AutoApproveFix    bool
	OCRBinary         string
	OCRTimeout        time.Duration
	OCREffort         string
	OCRAPIBase        string
	OCRAPIKey         string
	OCRModel          string
	OCRHome           string
	LoadRepoRules     bool
	ReviewMaxFindings int
	UserAgent         string
	SystemPrompt      string
}

// PR 表示 GitHub REST API 返回的精简 Pull Request 视图。
type PR struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Head   struct {
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

type stateFile struct {
	Version  int               `json:"version"`
	Reviewed map[string]string `json:"reviewed"`
}

func logLine(format string, args ...any) {
	ts := time.Now().UTC().Format(time.RFC3339)
	fmt.Printf("[%s] %s\n", ts, fmt.Sprintf(format, args...))
}

func parseBool(raw string, def bool) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return def
	}
	return s == "1" || s == "true" || s == "yes" || s == "on"
}

func parseIntEnv(key string, def, minVal int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < minVal {
		return def
	}
	return n
}

func parseSet(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, item := range strings.Split(raw, ",") {
		v := strings.ToLower(strings.TrimSpace(item))
		if v != "" {
			out[v] = true
		}
	}
	return out
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// parseRSAPrivateKey 解析 PEM 编码的 RSA 私钥（兼容 PKCS#1 与 PKCS#8）。
func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("无法解析 GitHub App PEM 私钥")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("解析 GitHub App 私钥失败（仅支持 PKCS#1/PKCS#8 RSA）: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("GitHub App 私钥不是 RSA 类型")
	}
	return rsaKey, nil
}

// loadConfig 从环境变量读取并校验配置。
func loadConfig() (Config, error) {
	keyFile := strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY_FILE"))
	keyInline := strings.TrimSpace(os.Getenv("GITHUB_APP_PRIVATE_KEY"))
	cfg := Config{
		GitHubToken:             strings.TrimSpace(os.Getenv("GITHUB_TOKEN")),
		GitHubAppID:             strings.TrimSpace(os.Getenv("GITHUB_APP_ID")),
		GitHubAppInstallationID: strings.TrimSpace(os.Getenv("GITHUB_APP_INSTALLATION_ID")),
		GitHubOwner:             strings.TrimSpace(os.Getenv("GITHUB_OWNER")),
		GitHubAPIBase:           strings.TrimRight(envOr("GITHUB_API_BASE", "https://api.github.com"), "/"),
		GitHubCloneBase:         strings.TrimRight(envOr("GITHUB_CLONE_BASE", "https://github.com"), "/"),
		AllowedRepos:            parseSet(os.Getenv("ALLOWED_REPOS")),
		IgnoreRepos:             parseSet(os.Getenv("IGNORE_REPOS")),
		AllowForks:              parseBool(os.Getenv("ALLOW_FORK_PRS"), false),
		ReviewDrafts:            parseBool(os.Getenv("REVIEW_DRAFTS"), false),
		ReviewExistingOnStart:   parseBool(os.Getenv("REVIEW_EXISTING_ON_START"), false),
		PollInterval:            time.Duration(parseIntEnv("POLL_INTERVAL_SECONDS", 30, 10)) * time.Second,
		MaxReviewsPerPoll:       parseIntEnv("MAX_REVIEWS_PER_POLL", 5, 1),
		StatePath:               envOr("STATE_PATH", "/data/state.json"),

		ReviewEngine:     strings.ToLower(envOr("REVIEW_ENGINE", "llm")),
		FXBinary:         envOr("FX_BINARY", "fx"),
		FXTimeout:        time.Duration(parseIntEnv("FX_TIMEOUT_SECONDS", 480, 60)) * time.Second,
		FXMinDiffChars:   parseIntEnv("FX_MIN_DIFF_CHARS", 0, 0),
		FXMaxSteps:       parseIntEnv("FX_MAX_STEPS", 12, 0),
		LLMAPIBase:       strings.TrimRight(strings.TrimSpace(os.Getenv("REVIEW_API_BASE")), "/"),
		LLMAPIKey:        strings.TrimSpace(os.Getenv("REVIEW_API_KEY")),
		LLMModelFast:     envOr("REVIEW_MODEL", "gpt-4o-mini"),
		LLMModelDeep:     strings.TrimSpace(os.Getenv("REVIEW_MODEL_DEEP")),
		LLMModelVerify:   strings.TrimSpace(os.Getenv("REVIEW_VERIFY_MODEL")),
		LLMModelFallback: strings.TrimSpace(os.Getenv("REVIEW_FALLBACK_MODEL")),
		LLMDeepThreshold: parseIntEnv("REVIEW_DEEP_THRESHOLD", 8000, 1000),
		LLMMaxDiffChars:  parseIntEnv("REVIEW_MAX_DIFF_CHARS", 60000, 2000),
		// 部分 OpenAI 兼容网关/推理模型拒绝 temperature 与 max_tokens，默认不发。
		LLMSendSampling:   parseBool(os.Getenv("REVIEW_SEND_SAMPLING_PARAMS"), false),
		LLMTimeout:        time.Duration(parseIntEnv("REVIEW_TIMEOUT_SECONDS", 120, 15)) * time.Second,
		ReviewVerifyPass:  parseBool(os.Getenv("REVIEW_VERIFY_PASS"), true),
		IncrementalReview: parseBool(os.Getenv("REVIEW_INCREMENTAL"), true),
		AutoApproveFix:    parseBool(os.Getenv("REVIEW_AUTO_APPROVE_FIX"), false),
		OCRBinary:         envOr("OCR_BINARY", "ocr"),
		OCRTimeout:        time.Duration(parseIntEnv("OCR_TIMEOUT_SECONDS", 600, 60)) * time.Second,
		OCREffort:         strings.TrimSpace(os.Getenv("OCR_EFFORT")),
		OCRAPIBase:        strings.TrimRight(strings.TrimSpace(os.Getenv("OCR_API_BASE")), "/"),
		OCRAPIKey:         strings.TrimSpace(os.Getenv("OCR_API_KEY")),
		OCRModel:          strings.TrimSpace(os.Getenv("OCR_MODEL")),
		OCRHome:           strings.TrimSpace(os.Getenv("OCR_HOME")),
		LoadRepoRules:     parseBool(os.Getenv("REVIEW_LOAD_REPO_RULES"), true),
		ReviewMaxFindings: parseIntEnv("REVIEW_MAX_FINDINGS", 6, 1),
		UserAgent:         envOr("USER_AGENT", "pr-review-bot/1.0"),
		SystemPrompt:      envOr("REVIEW_SYSTEM_PROMPT", defaultSystemPrompt),
	}
	if cfg.LLMModelDeep == "" {
		cfg.LLMModelDeep = cfg.LLMModelFast
	}
	if cfg.LLMModelVerify == "" {
		cfg.LLMModelVerify = cfg.LLMModelDeep
	}
	if cfg.OCRAPIBase == "" {
		cfg.OCRAPIBase = cfg.LLMAPIBase
	}
	if cfg.OCRAPIKey == "" {
		cfg.OCRAPIKey = cfg.LLMAPIKey
	}
	if cfg.OCRModel == "" {
		cfg.OCRModel = cfg.LLMModelFast
	}
	if p := strings.TrimSpace(os.Getenv("REVIEW_SYSTEM_PROMPT_FILE")); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			return Config{}, fmt.Errorf("读取 REVIEW_SYSTEM_PROMPT_FILE 失败: %w", err)
		}
		if s := strings.TrimSpace(string(b)); s != "" {
			cfg.SystemPrompt = s
		}
	}

	useApp := cfg.GitHubAppID != "" || cfg.GitHubAppInstallationID != "" || keyFile != "" || keyInline != ""
	var missing []string
	if useApp {
		if cfg.GitHubAppID == "" {
			missing = append(missing, "GITHUB_APP_ID")
		}
		switch {
		case keyFile != "":
			b, err := os.ReadFile(keyFile)
			if err != nil {
				return Config{}, fmt.Errorf("读取 GITHUB_APP_PRIVATE_KEY_FILE 失败: %w", err)
			}
			key, err := parseRSAPrivateKey(b)
			if err != nil {
				return Config{}, err
			}
			cfg.GitHubAppPrivateKey = key
		case keyInline != "":
			normalized := strings.ReplaceAll(keyInline, `\n`, "\n")
			key, err := parseRSAPrivateKey([]byte(normalized))
			if err != nil {
				return Config{}, err
			}
			cfg.GitHubAppPrivateKey = key
		default:
			missing = append(missing, "GITHUB_APP_PRIVATE_KEY_FILE (or GITHUB_APP_PRIVATE_KEY)")
		}
		if cfg.GitHubOwner == "" && len(cfg.AllowedRepos) == 0 && cfg.GitHubAppInstallationID == "" {
			missing = append(missing, "GITHUB_OWNER (or GITHUB_APP_INSTALLATION_ID / ALLOWED_REPOS)")
		}
	} else {
		if cfg.GitHubToken == "" {
			missing = append(missing, "GITHUB_TOKEN (or GITHUB_APP_ID + GITHUB_APP_PRIVATE_KEY_FILE)")
		}
		if cfg.GitHubOwner == "" && len(cfg.AllowedRepos) == 0 {
			missing = append(missing, "GITHUB_OWNER (or ALLOWED_REPOS)")
		}
	}
	if cfg.LLMAPIBase == "" {
		missing = append(missing, "REVIEW_API_BASE")
	}
	if cfg.LLMAPIKey == "" {
		missing = append(missing, "REVIEW_API_KEY")
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("缺少必要环境变量: %s", strings.Join(missing, ", "))
	}
	if !strings.HasPrefix(cfg.LLMAPIBase, "https://") && !strings.HasPrefix(cfg.LLMAPIBase, "http://") {
		return Config{}, errors.New("REVIEW_API_BASE 必须以 http:// 或 https:// 开头")
	}
	if cfg.ReviewEngine != "llm" && cfg.ReviewEngine != "fx" {
		return Config{}, fmt.Errorf("不支持的 REVIEW_ENGINE: %q（仅支持 llm 或 fx）", cfg.ReviewEngine)
	}
	return cfg, nil
}

// shouldSkipFile 判断路径是否属于锁文件、生成物或二进制资源。
func shouldSkipFile(filePath string) bool {
	norm := "/" + strings.TrimPrefix(filePath, "./")
	base := path.Base(filePath)
	if skipBasenames[base] {
		return true
	}
	lower := strings.ToLower(base)
	for _, suf := range skipSuffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	for _, part := range skipPathParts {
		if strings.Contains(norm, part) {
			return true
		}
	}
	return false
}

// filterDiff 按 diff --git 头切分并过滤噪音文件。
func filterDiff(raw string) (filtered string, keptFiles, skippedFiles []string) {
	lines := strings.SplitAfter(raw, "\n")
	var chunks []string
	var cur strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") && cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
		cur.WriteString(line)
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}

	var kept strings.Builder
	for _, chunk := range chunks {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		filePath := ""
		if m := diffHeaderRe.FindStringSubmatch(chunk); m != nil {
			filePath = m[2]
		}
		if filePath != "" && shouldSkipFile(filePath) {
			skippedFiles = append(skippedFiles, filePath)
			continue
		}
		kept.WriteString(chunk)
		if filePath != "" {
			keptFiles = append(keptFiles, filePath)
		}
	}
	return kept.String(), keptFiles, skippedFiles
}

func selectModel(cfg Config, diffLen int, override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if diffLen >= cfg.LLMDeepThreshold {
		return cfg.LLMModelDeep
	}
	return cfg.LLMModelFast
}

func parseOwners(raw string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, item := range strings.Split(raw, ",") {
		v := strings.ToLower(strings.TrimSpace(item))
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func ownerMatches(cfg Config, owner string) bool {
	owners := parseOwners(cfg.GitHubOwner)
	if len(owners) == 0 {
		return true
	}
	for _, o := range owners {
		if strings.EqualFold(o, owner) {
			return true
		}
	}
	return false
}

func isReviewablePR(cfg Config, repo string, pr PR) (bool, string) {
	repoKey := strings.ToLower(repo)
	if cfg.IgnoreRepos[repoKey] {
		return false, "ignored_repo"
	}
	if len(cfg.AllowedRepos) > 0 && !cfg.AllowedRepos[repoKey] {
		return false, "not_in_allowlist"
	}
	if len(cfg.AllowedRepos) == 0 && cfg.GitHubOwner != "" {
		owner, _, _ := strings.Cut(repo, "/")
		if !ownerMatches(cfg, owner) {
			return false, "owner_mismatch"
		}
	}
	if pr.State != "open" {
		return false, "not_open"
	}
	if pr.Draft && !cfg.ReviewDrafts {
		return false, "draft"
	}
	headRepo := ""
	if pr.Head.Repo != nil {
		headRepo = pr.Head.Repo.FullName
	}
	baseRepo := repo
	if pr.Base.Repo != nil && pr.Base.Repo.FullName != "" {
		baseRepo = pr.Base.Repo.FullName
	}
	if !cfg.AllowForks && (headRepo == "" || !strings.EqualFold(headRepo, baseRepo)) {
		return false, "fork_pr"
	}
	return true, ""
}

func loadState(filePath string) (map[string]string, bool, error) {
	b, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]string), true, nil
		}
		return nil, false, err
	}
	var sf stateFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, false, fmt.Errorf("解析状态文件失败: %w", err)
	}
	if sf.Reviewed == nil {
		sf.Reviewed = make(map[string]string)
	}
	return sf.Reviewed, false, nil
}

func saveState(filePath string, reviewed map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(stateFile{Version: 1, Reviewed: reviewed}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ghBackend 便于离线测试替换 GitHub REST 交互。
type ghBackend interface {
	listRepos(ctx context.Context, cfg Config) ([]string, error)
	listOpenPRs(ctx context.Context, repo string) ([]PR, error)
	getPR(ctx context.Context, repo string, number int) (PR, error)
	getPRDiff(ctx context.Context, repo string, number int) (string, error)
	compareCommits(ctx context.Context, repo, baseSHA, headSHA string) (commitCompare, error)
	getLastBotReviewSummary(ctx context.Context, repo string, number int, prevSHA string) string
	getRepoRules(ctx context.Context, repo, ref string) (string, []string)
	upsertPRComment(ctx context.Context, repo string, number int, body string) (string, error)
	createPRReview(ctx context.Context, repo string, number int, req pullReviewRequest) (string, error)
	authToken(ctx context.Context, repo string) (string, error)
}

type cachedInstall struct {
	id        string
	token     string
	expiresAt time.Time
}

// githubAppAuth 使用纯标准库生成 RS256 JWT 并按账号/Org 分别缓存、自动刷新 Installation Token。
type githubAppAuth struct {
	appID         string
	fixedInstID   string
	defaultOwners []string
	privateKey    *rsa.PrivateKey
	now           func() time.Time

	mu       sync.Mutex
	installs map[string]*cachedInstall
}

func signAppJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	headerJSON := []byte(`{"alg":"RS256","typ":"JWT"}`)
	claimsJSON, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": appID,
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerJSON) + "." + enc.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("签发 GitHub App JWT 失败: %w", err)
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

func (a *githubAppAuth) tokenForOwner(ctx context.Context, g *githubClient, owner string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	key := strings.ToLower(strings.TrimSpace(owner))
	if key == "" && len(a.defaultOwners) == 1 {
		key = a.defaultOwners[0]
	}
	cacheKey := key
	if a.fixedInstID != "" {
		cacheKey = "fixed:" + a.fixedInstID
	}
	if a.installs == nil {
		a.installs = make(map[string]*cachedInstall)
	}
	entry := a.installs[cacheKey]
	if entry == nil {
		entry = &cachedInstall{id: a.fixedInstID}
		a.installs[cacheKey] = entry
	}

	now := a.now()
	// 提前 2 分钟刷新，避免 1 小时有效的 Installation Token 在请求途中过期。
	if entry.token != "" && now.Add(2*time.Minute).Before(entry.expiresAt) {
		return entry.token, nil
	}

	jwt, err := signAppJWT(a.appID, a.privateKey, now)
	if err != nil {
		return "", err
	}
	if entry.id == "" {
		id, err := a.resolveInstallationID(ctx, g, jwt, key)
		if err != nil {
			return "", err
		}
		entry.id = id
	}
	raw, err := g.doWithToken(ctx, http.MethodPost, fmt.Sprintf("app/installations/%s/access_tokens", entry.id), "application/vnd.github+json", jwt, nil)
	if err != nil {
		return "", fmt.Errorf("换取 GitHub App Installation Token 失败（owner=%q）: %w", key, err)
	}
	var resp struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("解析 Installation Token 响应失败: %w", err)
	}
	if resp.Token == "" {
		return "", errors.New("GitHub App 返回空 Installation Token")
	}
	if resp.ExpiresAt.IsZero() {
		resp.ExpiresAt = now.Add(55 * time.Minute)
	}
	entry.token = resp.Token
	entry.expiresAt = resp.ExpiresAt
	return entry.token, nil
}

func (a *githubAppAuth) resolveInstallationID(ctx context.Context, g *githubClient, jwt, owner string) (string, error) {
	var all []struct {
		ID      int64 `json:"id"`
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
	}
	for page := 1; page <= 10; page++ {
		raw, err := g.doWithToken(ctx, http.MethodGet, fmt.Sprintf("app/installations?per_page=100&page=%d", page), "application/vnd.github+json", jwt, nil)
		if err != nil {
			return "", fmt.Errorf("查询 GitHub App 安装列表失败: %w", err)
		}
		var items []struct {
			ID      int64 `json:"id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			return "", fmt.Errorf("解析 GitHub App 安装列表失败: %w", err)
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			if owner != "" && strings.EqualFold(it.Account.Login, owner) {
				return strconv.FormatInt(it.ID, 10), nil
			}
			all = append(all, it)
		}
		if len(items) < 100 {
			break
		}
	}
	if owner == "" && len(all) == 1 {
		return strconv.FormatInt(all[0].ID, 10), nil
	}
	return "", fmt.Errorf("未找到匹配的 GitHub App 安装（owner=%q，共 %d 个安装），请检查是否已安装 App 或显式设置 GITHUB_APP_INSTALLATION_ID", owner, len(all))
}

type githubClient struct {
	apiBase   string
	token     string
	appAuth   *githubAppAuth
	userAgent string
	client    *http.Client
}

func newGitHubClient(cfg Config) *githubClient {
	var appAuth *githubAppAuth
	if cfg.GitHubAppID != "" && cfg.GitHubAppPrivateKey != nil {
		appAuth = &githubAppAuth{
			appID:         cfg.GitHubAppID,
			fixedInstID:   cfg.GitHubAppInstallationID,
			defaultOwners: parseOwners(cfg.GitHubOwner),
			privateKey:    cfg.GitHubAppPrivateKey,
			now:           time.Now,
			installs:      make(map[string]*cachedInstall),
		}
	}
	return &githubClient{
		apiBase:   strings.TrimRight(cfg.GitHubAPIBase, "/"),
		token:     cfg.GitHubToken,
		appAuth:   appAuth,
		userAgent: cfg.UserAgent,
		client:    &http.Client{Timeout: 30 * time.Second},
	}
}

func ownerFromPath(relPath string) string {
	trimmed := strings.TrimLeft(relPath, "/")
	if rest, ok := strings.CutPrefix(trimmed, "repos/"); ok {
		owner, _, _ := strings.Cut(rest, "/")
		return owner
	}
	return ""
}

func (g *githubClient) authToken(ctx context.Context, repo string) (string, error) {
	if g.appAuth != nil {
		owner, _, _ := strings.Cut(repo, "/")
		return g.appAuth.tokenForOwner(ctx, g, owner)
	}
	return g.token, nil
}

func (g *githubClient) doForOwner(ctx context.Context, owner, method, relPath, accept string, payload any) ([]byte, error) {
	tok := g.token
	if g.appAuth != nil {
		var err error
		tok, err = g.appAuth.tokenForOwner(ctx, g, owner)
		if err != nil {
			return nil, err
		}
	}
	return g.doWithToken(ctx, method, relPath, accept, tok, payload)
}

func (g *githubClient) do(ctx context.Context, method, relPath, accept string, payload any) ([]byte, error) {
	return g.doForOwner(ctx, ownerFromPath(relPath), method, relPath, accept, payload)
}

func (g *githubClient) doWithToken(ctx context.Context, method, relPath, accept, token string, payload any) ([]byte, error) {
	url := relPath
	if !strings.HasPrefix(relPath, "http") {
		url = g.apiBase + "/" + strings.TrimLeft(relPath, "/")
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", g.userAgent)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(data)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, fmt.Errorf("GitHub API %s %s HTTP %d: %s", method, relPath, resp.StatusCode, snippet)
	}
	return data, nil
}

func (g *githubClient) listRepos(ctx context.Context, cfg Config) ([]string, error) {
	var repos []string
	if len(cfg.AllowedRepos) > 0 {
		for r := range cfg.AllowedRepos {
			if !cfg.IgnoreRepos[strings.ToLower(r)] {
				repos = append(repos, r)
			}
		}
		sort.Strings(repos)
		return repos, nil
	}
	type repoItem struct {
		FullName string `json:"full_name"`
		Archived bool   `json:"archived"`
	}
	seen := make(map[string]bool)
	appendItems := func(items []repoItem) {
		for _, it := range items {
			if it.Archived || it.FullName == "" {
				continue
			}
			key := strings.ToLower(it.FullName)
			if seen[key] || cfg.IgnoreRepos[key] {
				continue
			}
			owner, _, _ := strings.Cut(it.FullName, "/")
			if ownerMatches(cfg, owner) {
				seen[key] = true
				repos = append(repos, it.FullName)
			}
		}
	}

	if g.appAuth != nil {
		owners := parseOwners(cfg.GitHubOwner)
		if len(owners) == 0 {
			owners = []string{""}
		}
		for _, targetOwner := range owners {
			for page := 1; page <= 20; page++ {
				raw, err := g.doForOwner(ctx, targetOwner, http.MethodGet, fmt.Sprintf("installation/repositories?per_page=100&page=%d", page), "application/vnd.github+json", nil)
				if err != nil {
					return nil, err
				}
				var wrapper struct {
					Repositories []repoItem `json:"repositories"`
				}
				if err := json.Unmarshal(raw, &wrapper); err != nil {
					return nil, err
				}
				if len(wrapper.Repositories) == 0 {
					break
				}
				appendItems(wrapper.Repositories)
				if len(wrapper.Repositories) < 100 {
					break
				}
			}
		}
		return repos, nil
	}

	for page := 1; page <= 20; page++ {
		raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("user/repos?affiliation=owner&per_page=100&page=%d", page), "application/vnd.github+json", nil)
		if err != nil {
			return nil, err
		}
		var items []repoItem
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			break
		}
		appendItems(items)
		if len(items) < 100 {
			break
		}
	}
	return repos, nil
}

func (g *githubClient) listOpenPRs(ctx context.Context, repo string) ([]PR, error) {
	raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls?state=open&per_page=100&sort=updated&direction=desc", repo), "application/vnd.github+json", nil)
	if err != nil {
		return nil, err
	}
	var prs []PR
	if err := json.Unmarshal(raw, &prs); err != nil {
		return nil, err
	}
	return prs, nil
}

func (g *githubClient) getPR(ctx context.Context, repo string, number int) (PR, error) {
	raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls/%d", repo, number), "application/vnd.github+json", nil)
	if err != nil {
		return PR{}, err
	}
	var pr PR
	if err := json.Unmarshal(raw, &pr); err != nil {
		return PR{}, err
	}
	return pr, nil
}

func (g *githubClient) getPRDiff(ctx context.Context, repo string, number int) (string, error) {
	// GitHub App 仅授予 Pull requests 权限时，Accept: v3.diff 在私有仓会返回 403；
	// 改用 /pulls/{number}/files 可在最小权限下获取逐文件 patch。
	var out strings.Builder
	for page := 1; page <= 10; page++ {
		raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100&page=%d", repo, number, page), "application/vnd.github+json", nil)
		if err != nil {
			return "", err
		}
		var files []githubDiffFile
		if err := json.Unmarshal(raw, &files); err != nil {
			return "", fmt.Errorf("解析 PR 文件列表失败: %w", err)
		}
		if len(files) == 0 {
			break
		}
		out.WriteString(formatFilesDiff(files))
		if len(files) < 100 {
			break
		}
	}
	return out.String(), nil
}

func (g *githubClient) upsertPRComment(ctx context.Context, repo string, number int, body string) (string, error) {
	var existingID int64
	for page := 1; page <= 10; page++ {
		raw, err := g.do(ctx, http.MethodGet, fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100&page=%d", repo, number, page), "application/vnd.github+json", nil)
		if err != nil {
			return "", err
		}
		var items []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			return "", err
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			if strings.Contains(it.Body, commentMarker) {
				existingID = it.ID
				break
			}
		}
		if existingID != 0 || len(items) < 100 {
			break
		}
	}

	payload := map[string]string{"body": body}
	if existingID != 0 {
		if _, err := g.do(ctx, http.MethodPatch, fmt.Sprintf("repos/%s/issues/comments/%d", repo, existingID), "application/vnd.github+json", payload); err != nil {
			return "", err
		}
		return fmt.Sprintf("updated:%d", existingID), nil
	}
	if _, err := g.do(ctx, http.MethodPost, fmt.Sprintf("repos/%s/issues/%d/comments", repo, number), "application/vnd.github+json", payload); err != nil {
		return "", err
	}
	return "created", nil
}

type llmFunc func(ctx context.Context, cfg Config, model, systemPrompt, userPrompt string) (string, error)

func callOpenAICompatible(ctx context.Context, cfg Config, model, systemPrompt, userPrompt string) (string, error) {
	reqBody := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	if cfg.LLMSendSampling {
		reqBody["temperature"] = 0
		reqBody["max_tokens"] = 2048
	}
	b, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.LLMAPIBase+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.LLMAPIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", cfg.UserAgent)

	client := &http.Client{Timeout: cfg.LLMTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(raw)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return "", fmt.Errorf("LLM HTTP %d: %s", resp.StatusCode, snippet)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("解析 LLM 响应失败: %w", err)
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", errors.New("LLM 返回空审查内容")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func limitList(items []string, limit int) []string {
	if len(items) > limit {
		return items[:limit]
	}
	return items
}

func runPass1(ctx context.Context, cfg Config, repo string, prNumber int, model, prompt string, llm llmFunc) (usedModel string, findings []reviewFinding, err error) {
	raw, err := llm(ctx, cfg, model, cfg.SystemPrompt, prompt)
	if err == nil {
		findings, err = parseFindingsJSON(raw)
		if err != nil {
			logLine("%s#%d 初审 JSON 解析失败，尝试一次 LLM 格式修复: %v", repo, prNumber, err)
			if repaired, rErr := repairFindingsJSON(ctx, cfg, model, raw, llm); rErr == nil {
				logLine("%s#%d 初审 JSON 格式修复成功（findings=%d）", repo, prNumber, len(repaired))
				return model, repaired, nil
			} else {
				err = fmt.Errorf("%w; %v", err, rErr)
			}
		}
	}
	if err != nil {
		if cfg.LLMModelFallback == "" || cfg.LLMModelFallback == model {
			return model, nil, err
		}
		logLine("%s#%d 主模型 %s 失败，尝试备选 %s: %v", repo, prNumber, model, cfg.LLMModelFallback, err)
		model = cfg.LLMModelFallback
		raw, err = llm(ctx, cfg, model, cfg.SystemPrompt, prompt)
		if err != nil {
			return model, nil, err
		}
		findings, err = parseFindingsJSON(raw)
		if err != nil {
			return model, nil, err
		}
	}
	return model, findings, nil
}

func buildVerifyPrompt(basePrompt string, candidates []reviewFinding) (string, error) {
	items := make([]map[string]any, 0, len(candidates))
	for i, f := range candidates {
		items = append(items, map[string]any{
			"index":      i,
			"severity":   f.Severity,
			"path":       f.Path,
			"start_line": f.StartLine,
			"line":       f.Line,
			"title":      f.Title,
			"summary":    f.Summary,
			"details":    f.Details,
			"example":    f.Example,
			"rule_quote": f.RuleQuote,
		})
	}
	b, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return "", err
	}
	return basePrompt + "\n\n【待复核的初审候选问题（请逐条核查是否为误报）】\n```json\n" + string(b) + "\n```", nil
}

// tryAutoApproveFixCommit 用 Open Code Review 复审上一次审查有遗留问题后的修复提交（prevSHA..headSHA）。
// 仅当 OCR 完整审完且零评论时自动提交 GitHub APPROVE 审查；否则返回 false 由常规 fx 流程继续审查。
func tryAutoApproveFixCommit(ctx context.Context, cfg Config, gh ghBackend, repo string, pr PR, prevSHA string, aheadBy int, priorFindings string, dryRun bool) (bool, error) {
	tok, err := gh.authToken(ctx, repo)
	if err != nil {
		return false, err
	}
	res, meta, err := runOCRFixReview(ctx, cfg, tok, repo, pr, prevSHA, aheadBy, priorFindings)
	if err != nil {
		return false, err
	}
	commentCount := len(res.Comments)
	logLine("%s#%d@%s ocr fix 复审统计：provider=%s model=%s status=%s files=%d comments=%d tokens=%d wall=%ds",
		repo, pr.Number, shortSHA(pr.Head.SHA), meta.Provider, meta.Model, res.Status, meta.Files, commentCount, meta.Tokens, meta.WallSeconds)
	if res.Status != "complete" || commentCount > 0 {
		logLine("%s#%d@%s ocr fix 复审未通过（status=%s, comments=%d），交由常规审查处理", repo, pr.Number, shortSHA(pr.Head.SHA), res.Status, commentCount)
		return false, nil
	}
	body := fmt.Sprintf("%s\n**PR-Review-Bot** 已复审 fix 提交（增量 `%s..%s`）未发现问题，自动批准。\n\n<sub>commit `%s`（增量 `%s..%s`） · OCR `%s` · 自动批准</sub>",
		commentMarker, shortSHA(prevSHA), shortSHA(pr.Head.SHA), shortSHA(pr.Head.SHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA), meta.Model)
	if dryRun {
		fmt.Println(body)
		return true, nil
	}
	action, err := gh.createPRReview(ctx, repo, pr.Number, pullReviewRequest{
		CommitID: pr.Head.SHA,
		Event:    "APPROVE",
		Body:     body,
	})
	if err != nil {
		return false, err
	}
	logLine("%s#%d@%s ocr 自动审批 fix 提交完成（%s, %s）", repo, pr.Number, shortSHA(pr.Head.SHA), meta.Model, action)
	return true, nil
}

func reviewPR(ctx context.Context, cfg Config, gh ghBackend, repo string, pr PR, prevSHA, modelOverride string, dryRun bool, llm llmFunc) (string, error) {
	rawDiff, err := gh.getPRDiff(ctx, repo, pr.Number)
	if err != nil {
		return "", err
	}
	fullFiltered, fullKeptFiles, fullSkippedFiles := filterDiff(rawDiff)
	if strings.TrimSpace(fullFiltered) == "" {
		note := fmt.Sprintf("%s\n**PR-Review-Bot** 本次 PR 仅包含锁文件/生成物或资源文件（忽略 %d 个文件），无需代码审查。\n\n<sub>commit `%s`</sub>",
			commentMarker, len(fullSkippedFiles), shortSHA(pr.Head.SHA))
		if dryRun {
			fmt.Println(note)
		} else if _, err := gh.upsertPRComment(ctx, repo, pr.Number, note); err != nil {
			return "", err
		}
		return "skipped", nil
	}
	// 始终基于完整 PR diff（base...head）建立行内锚定白名单，避免增量复审命中回滚行或截断外行号触发 GitHub 422。
	fullValidRightLines := annotateDiff(fullFiltered).ValidRightLines

	filtered, keptFiles, skippedFiles := fullFiltered, fullKeptFiles, fullSkippedFiles
	var scope reviewScope
	if (cfg.IncrementalReview || cfg.AutoApproveFix) && prevSHA != "" && prevSHA != pr.Head.SHA {
		cmp, cmpErr := gh.compareCommits(ctx, repo, prevSHA, pr.Head.SHA)
		switch {
		case cmpErr != nil:
			logLine("%s#%d@%s 增量对比 %s..%s 失败，回退全量审查: %v", repo, pr.Number, shortSHA(pr.Head.SHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA), cmpErr)
		case cmp.Status == "identical":
			note := fmt.Sprintf("%s\n**PR-Review-Bot** 本次提交相对上次已审提交 `%s` 无代码变更，跳过重复审查。\n\n<sub>commit `%s`（增量 `%s..%s`）</sub>",
				commentMarker, shortSHA(prevSHA), shortSHA(pr.Head.SHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA))
			if dryRun {
				fmt.Println(note)
			} else if _, err := gh.upsertPRComment(ctx, repo, pr.Number, note); err != nil {
				return "", err
			}
			logLine("%s#%d@%s 相对 %s 无代码差异，跳过重复审查", repo, pr.Number, shortSHA(pr.Head.SHA), shortSHA(prevSHA))
			return "skipped", nil
		case cmp.Status != "ahead" || cmp.BehindBy > 0:
			logLine("%s#%d@%s 检测到分支改写/变基（status=%s, behind=%d），回退全量审查", repo, pr.Number, shortSHA(pr.Head.SHA), cmp.Status, cmp.BehindBy)
		case cmp.HasMerge:
			logLine("%s#%d@%s 增量区间含合并提交，回退全量审查", repo, pr.Number, shortSHA(pr.Head.SHA))
		case cmp.TotalFiles >= 300:
			logLine("%s#%d@%s 增量文件数达到 Compare API 上限（%d），回退全量审查", repo, pr.Number, shortSHA(pr.Head.SHA), cmp.TotalFiles)
		default:
			priorFindings := gh.getLastBotReviewSummary(ctx, repo, pr.Number, prevSHA)
			if cfg.AutoApproveFix && strings.TrimSpace(priorFindings) != "" {
				approved, aErr := tryAutoApproveFixCommit(ctx, cfg, gh, repo, pr, prevSHA, cmp.AheadBy, priorFindings, dryRun)
				if aErr != nil {
					logLine("%s#%d@%s ocr fix 复审失败，回退常规审查: %v", repo, pr.Number, shortSHA(pr.Head.SHA), aErr)
				} else if approved {
					return "ocr-auto-approve", nil
				}
			}
			if cfg.IncrementalReview {
				incFiltered, incKept, incSkipped := filterDiff(cmp.Diff)
				if strings.TrimSpace(incFiltered) == "" {
					note := fmt.Sprintf("%s\n**PR-Review-Bot** 本次增量提交仅包含锁文件/生成物或无代码变更（忽略 %d 个文件），跳过重复审查。\n\n<sub>commit `%s`（增量 `%s..%s`）</sub>",
						commentMarker, len(incSkipped), shortSHA(pr.Head.SHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA))
					if dryRun {
						fmt.Println(note)
					} else if _, err := gh.upsertPRComment(ctx, repo, pr.Number, note); err != nil {
						return "", err
					}
					logLine("%s#%d@%s 增量提交（%s..%s）无待审代码文件（忽略 %d 个），跳过重复审查", repo, pr.Number, shortSHA(pr.Head.SHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA), len(incSkipped))
					return "skipped", nil
				}
				if len(incFiltered) < len(fullFiltered) {
					filtered, keptFiles, skippedFiles = incFiltered, incKept, incSkipped
					scope = reviewScope{
						Incremental:   true,
						PrevSHA:       prevSHA,
						PriorFindings: priorFindings,
						FullFileCount: len(fullKeptFiles),
					}
					logLine("%s#%d@%s 启用增量复审（%s..%s，%d/%d 文件，diff %d/%d 字节，上轮问题 %d 字节）",
						repo, pr.Number, shortSHA(pr.Head.SHA), shortSHA(prevSHA), shortSHA(pr.Head.SHA),
						len(keptFiles), len(fullKeptFiles), len(filtered), len(fullFiltered), len(scope.PriorFindings))
				} else {
					logLine("%s#%d@%s 增量 diff（%d 字节）未小于全量（%d 字节），回退全量审查",
						repo, pr.Number, shortSHA(pr.Head.SHA), len(incFiltered), len(fullFiltered))
				}
			}
		}
	}

	truncated := false
	if len(filtered) > cfg.LLMMaxDiffChars {
		filtered = truncateUTF8(filtered, cfg.LLMMaxDiffChars)
		truncated = true
	}
	ann := annotateDiff(filtered)

	var repoRules string
	var loadedRules []string
	if cfg.LoadRepoRules {
		repoRules, loadedRules = gh.getRepoRules(ctx, repo, pr.Base.Ref)
	}

	model := selectModel(cfg, len(filtered), modelOverride)
	var usedModel string
	var findings []reviewFinding
	var rawCount int
	verifyModel := ""
	displayModel := model

	if cfg.ReviewEngine == "fx" && len(filtered) >= cfg.FXMinDiffChars {
		tok, err := gh.authToken(ctx, repo)
		if err != nil {
			return "", err
		}
		fxFindings, meta, err := runFXReview(ctx, cfg, tok, repo, pr, model, ann, keptFiles, skippedFiles, truncated, repoRules, scope)
		if err != nil {
			var pe *fxParseError
			if !errors.As(err, &pe) || llm == nil {
				return "", err
			}
			logLine("%s#%d@%s fx JSON 解析失败，尝试一次 LLM 格式修复: %v", repo, pr.Number, shortSHA(pr.Head.SHA), pe.Err)
			repaired, rErr := repairFindingsJSON(ctx, cfg, model, pe.RawText, llm)
			if rErr != nil {
				return "", fmt.Errorf("%w; %v", pe, rErr)
			}
			fxFindings = repaired
			logLine("%s#%d@%s fx JSON 格式修复成功（findings=%d）", repo, pr.Number, shortSHA(pr.Head.SHA), len(fxFindings))
		}
		usedModel = model
		findings = fxFindings
		rawCount = len(findings)
		displayModel = fmt.Sprintf("%s · fx(%d步/%ds)", usedModel, meta.Steps, meta.WallSeconds)
		logLine("%s#%d@%s fx 审查统计：model=%s steps=%d tools=%d in=%d(cache=%d) out=%d wall=%ds findings=%d",
			repo, pr.Number, shortSHA(pr.Head.SHA), usedModel, meta.Steps, meta.ToolCalls, meta.InputTokens, meta.CacheReadTokens, meta.OutputTokens, meta.WallSeconds, len(findings))
	} else {
		body := truncateUTF8(pr.Body, 2000)
		parts := []string{
			fmt.Sprintf("仓库：%s#%d", repo, pr.Number),
			fmt.Sprintf("PR 标题：%s", pr.Title),
		}
		if strings.TrimSpace(body) != "" {
			parts = append(parts, "PR 描述：\n"+body)
		} else {
			parts = append(parts, "PR 描述：（无）")
		}
		if scope.Incremental {
			parts = append(parts, fmt.Sprintf("【增量复审范围】本次仅审查 `%s..%s` 的新增提交变更（整个 PR 共 %d 个文件），请重点检查增量改动是否引入新问题以及上轮问题是否已修复。", shortSHA(scope.PrevSHA), shortSHA(pr.Head.SHA), scope.FullFileCount))
			if strings.TrimSpace(scope.PriorFindings) != "" {
				parts = append(parts, "【上轮审查指出的问题】\n"+scope.PriorFindings)
			}
		}
		if repoRules != "" {
			parts = append(parts, "【仓库审查规则（来自 base 分支，必须遵守）】\n"+repoRules)
		}
		parts = append(parts, fmt.Sprintf("待审查文件（%d）：%s", len(keptFiles), strings.Join(limitList(keptFiles, 40), ", ")))
		if len(skippedFiles) > 0 {
			parts = append(parts, fmt.Sprintf("已忽略锁文件/生成物（%d）：%s", len(skippedFiles), strings.Join(limitList(skippedFiles, 20), ", ")))
		}
		if truncated {
			parts = append(parts, fmt.Sprintf("注意：diff 超过 %d 字符已截断，请仅基于可见部分给出结论。", cfg.LLMMaxDiffChars))
		}
		parts = append(parts, "```diff\n"+ann.Text+"\n```")
		prompt := strings.Join(parts, "\n\n")

		usedModel, findings, err = runPass1(ctx, cfg, repo, pr.Number, model, prompt, llm)
		if err != nil {
			return "", err
		}
		displayModel = usedModel
		rawCount = len(findings)
		if len(findings) > 0 && cfg.ReviewVerifyPass {
			verifyModel = cfg.LLMModelVerify
			if verifyModel == "" {
				verifyModel = usedModel
			}
			vPrompt, err := buildVerifyPrompt(prompt, findings)
			if err != nil {
				logLine("%s#%d 构造复核 prompt 失败，保留初审结果: %v", repo, pr.Number, err)
				verifyModel = ""
			} else if vRaw, err := llm(ctx, cfg, verifyModel, verifierSystemPrompt, vPrompt); err != nil {
				logLine("%s#%d 二次复核(%s)失败，保留初审结果: %v", repo, pr.Number, verifyModel, err)
				verifyModel = ""
			} else if verified, err := parseVerifyJSON(vRaw, findings); err != nil {
				logLine("%s#%d 二次复核 JSON 解析失败，保留初审结果: %v", repo, pr.Number, err)
				verifyModel = ""
			} else {
				findings = verified
			}
		}
	}
	findings = sortAndCapFindings(findings, cfg.ReviewMaxFindings)

	if len(findings) == 0 {
		note := buildCleanCommentBody(displayModel, pr.Head.SHA, len(keptFiles), len(skippedFiles), truncated, cfg.LLMMaxDiffChars, loadedRules, scope.PrevSHA)
		if dryRun {
			fmt.Println(note)
			return usedModel, nil
		}
		action, err := gh.upsertPRComment(ctx, repo, pr.Number, note)
		if err != nil {
			return "", err
		}
		logLine("%s#%d@%s 审查完成（%s, clean %d->0, %s）", repo, pr.Number, shortSHA(pr.Head.SHA), displayModel, rawCount, action)
		return usedModel, nil
	}

	req := buildReviewPayload(pr.Head.SHA, findings, fullValidRightLines, len(keptFiles), len(skippedFiles), rawCount, truncated, cfg.LLMMaxDiffChars, displayModel, verifyModel, loadedRules, scope.PrevSHA)
	if dryRun {
		fmt.Println(formatDryRunReview(req))
		return usedModel, nil
	}
	action, err := gh.createPRReview(ctx, repo, pr.Number, req)
	if err != nil {
		return "", err
	}
	logLine("%s#%d@%s 审查完成（%s, %d->%d, %s）", repo, pr.Number, shortSHA(pr.Head.SHA), displayModel, rawCount, len(findings), action)
	return usedModel, nil
}

func pollOnce(ctx context.Context, cfg Config, gh ghBackend, reviewed map[string]string, firstBoot bool, llm llmFunc) (int, error) {
	repos, err := gh.listRepos(ctx, cfg)
	if err != nil {
		return 0, err
	}
	seedOnly := firstBoot && !cfg.ReviewExistingOnStart
	processed := 0
	dirty := false

	for _, repo := range repos {
		if ctx.Err() != nil {
			break
		}
		prs, err := gh.listOpenPRs(ctx, repo)
		if err != nil {
			logLine("拉取 %s PR 列表失败: %v", repo, err)
			continue
		}
		for _, pr := range prs {
			if ctx.Err() != nil {
				break
			}
			ok, _ := isReviewablePR(cfg, repo, pr)
			if !ok || pr.Head.SHA == "" {
				continue
			}
			key := fmt.Sprintf("%s#%d", repo, pr.Number)
			prevSHA := reviewed[key]
			if prevSHA == pr.Head.SHA {
				continue
			}
			if seedOnly {
				reviewed[key] = pr.Head.SHA
				dirty = true
				continue
			}
			if processed >= cfg.MaxReviewsPerPoll {
				break
			}
			if _, err := reviewPR(ctx, cfg, gh, repo, pr, prevSHA, "", false, llm); err != nil {
				logLine("审查 %s@%s 失败（下轮重试）: %v", key, shortSHA(pr.Head.SHA), err)
				continue
			}
			reviewed[key] = pr.Head.SHA
			processed++
			if err := saveState(cfg.StatePath, reviewed); err != nil {
				logLine("保存状态失败: %v", err)
			}
			dirty = false
		}
	}

	if seedOnly {
		if err := saveState(cfg.StatePath, reviewed); err != nil {
			return 0, err
		}
		logLine("首次启动已建立基线（扫描 %d 个仓库，登记 %d 个存量 PR，跳过历史刷屏）", len(repos), len(reviewed))
	} else if dirty {
		if err := saveState(cfg.StatePath, reviewed); err != nil {
			return processed, err
		}
	}
	return processed, nil
}

func parsePRRef(ref string) (string, int, error) {
	m := prRefRe.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil {
		return "", 0, fmt.Errorf("无效的 PR 引用（期望 owner/repo#123）: %s", ref)
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return "", 0, fmt.Errorf("无效的 PR 编号: %s", ref)
	}
	return m[1], n, nil
}

func main() {
	once := flag.Bool("once", false, "只执行一轮扫描后退出")
	prRef := flag.String("review-pr", "", "手动审查单个 PR，格式 owner/repo#123")
	sinceSHA := flag.String("since", "", "配合 --review-pr 使用，指定上次已审 commit SHA 执行增量复审")
	model := flag.String("model", "", "手动审查时覆盖模型名")
	dryRun := flag.Bool("dry-run", false, "配合 --review-pr 使用，只打印不评论")
	flag.Parse()

	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置错误: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	gh := newGitHubClient(cfg)

	if *prRef != "" {
		repo, number, err := parsePRRef(*prRef)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		pr, err := gh.getPR(ctx, repo, number)
		if err != nil {
			fmt.Fprintf(os.Stderr, "拉取 PR 失败: %v\n", err)
			os.Exit(1)
		}
		if _, err := reviewPR(ctx, cfg, gh, repo, pr, strings.TrimSpace(*sinceSHA), *model, *dryRun, callOpenAICompatible); err != nil {
			fmt.Fprintf(os.Stderr, "审查失败: %v\n", err)
			os.Exit(1)
		}
		if !*dryRun && pr.Head.SHA != "" {
			reviewed, _, err := loadState(cfg.StatePath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "读取状态失败: %v\n", err)
				os.Exit(1)
			}
			reviewed[fmt.Sprintf("%s#%d", repo, number)] = pr.Head.SHA
			if err := saveState(cfg.StatePath, reviewed); err != nil {
				fmt.Fprintf(os.Stderr, "保存状态失败: %v\n", err)
				os.Exit(1)
			}
		}
		return
	}

	reviewed, firstBoot, err := loadState(cfg.StatePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取状态失败: %v\n", err)
		os.Exit(1)
	}

	authMode := "pat"
	if cfg.GitHubAppID != "" {
		authMode = "app:" + cfg.GitHubAppID
	}
	logLine("启动 pr-review-bot (Go)：engine=%s auth=%s owner=%s fast=%s deep=%s interval=%s max_steps=%d incremental=%v allow_forks=%v existing_on_start=%v",
		cfg.ReviewEngine, authMode, cfg.GitHubOwner, cfg.LLMModelFast, cfg.LLMModelDeep, cfg.PollInterval, cfg.FXMaxSteps, cfg.IncrementalReview, cfg.AllowForks, cfg.ReviewExistingOnStart)

	for {
		count, err := pollOnce(ctx, cfg, gh, reviewed, firstBoot, callOpenAICompatible)
		firstBoot = false
		if err != nil {
			logLine("轮询异常: %v", err)
		} else if count > 0 {
			logLine("本轮完成审查 %d 个 PR", count)
		}
		if *once || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(cfg.PollInterval):
		}
	}
	logLine("收到停止信号，退出。")
}
