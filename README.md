# pr-review-bot

轻量、独立、零第三方依赖的 GitHub PR 自动代码审查机器人。

- **纯 Go 标准库 + `FROM scratch` 镜像**：零外部依赖、无 shell、无包管理器，编译后静态二进制运行在极小只读容器内（内存上限 64MB）。
- **主动轮询模式**：无需开放公网端口或配置 Webhook，覆盖个人账号下全部未归档私有/公开仓库，不侵入任何业务仓库。
- **OpenAI 兼容接口**：直接对接 CLIProxyAPI、new-api、LiteLLM、vLLM 等任意 `/v1/chat/completions` 网关。
- **高信噪比 Devin 风行内评论**：借鉴高星审查规范（严格误报黑名单 + 仓库 `REVIEW.md`/`AGENTS.md` 自动读取 + 二次复核去误报），顶层只留 1 行汇总，问题通过 GitHub Pull Request Review API 精准锚定到代码行，附 `<details>` 折叠详情与可选 `suggestion` 块；0 问题只输出短句绝不凑字数。
- **低噪音与幂等**：自动过滤锁文件与生成物；按 `(repo#pr, head_sha)` 去重；0 问题原地更新同一条带 `<!-- pr-review-bot -->` 标记的评论；首次启动默认只建基线不刷存量 PR。
- **默认安全加固**：拒绝 fork PR、忽略草稿 PR、非 root（`10001:10001`）、`read_only: true`、`cap_drop: [ALL]`、`no-new-privileges`、状态文件 `0600` 原子写入。

## 快速启动（Docker Compose）

```bash
cp .env.example .env
chmod 600 .env
# 编辑 .env 填入 GITHUB_TOKEN、GITHUB_OWNER、REVIEW_API_BASE、REVIEW_API_KEY、模型名
mkdir -p data && chown 10001:10001 data
docker compose up -d --build
docker compose logs -f
```

### 手动审查单个 PR

```bash
docker compose run --rm pr-review-bot --review-pr owner/repo#123 --dry-run
docker compose run --rm pr-review-bot --review-pr owner/repo#123
docker compose run --rm pr-review-bot --review-pr owner/repo#123 --model model-deep --dry-run
```

### 使用 GitHub App 身份（推荐）

使用 GitHub App 可让审查评论显示为 `<app-name>[bot]`，无需注册第二个账号，且 Installation Token 每小时自动轮换。

1. 在 GitHub `Settings → Developer settings → GitHub Apps → New GitHub App` 创建应用：
   - 取消勾选 `Webhook → Active`（本工具为轮询模式，无需公网地址）。
   - 最小仓库权限：`Metadata: Read-only`、`Pull requests: Read and write`；若希望自动读取目标仓库的 `REVIEW.md` / `AGENTS.md` / `CLAUDE.md`，再额外勾选 `Contents: Read-only`。
2. 记录 `App ID`，点击 `Generate a private key` 下载 `.pem` 私钥（权限设为 `0600`，建议 `chown 10001:10001`）。
3. 在 `Install App` 中将该应用安装到你的账号（全部仓库或指定仓库）。
4. 将 `.pem` 只读挂载进容器（例如在 `compose.yaml` 增加 `- ./github-app.pem:/run/secrets/github-app.pem:ro`），并在 `.env` 中配置：

```env
GITHUB_APP_ID=123456
GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/github-app.pem
# 可选：留空时按 GITHUB_OWNER 自动匹配对应安装
# GITHUB_APP_INSTALLATION_ID=
GITHUB_OWNER=your-github-username
```

### 可选：切换 `fx` Agent Loop 深度审查内核

默认 `REVIEW_ENGINE=llm` 使用零依赖 `FROM scratch` 两步流水线（内存 ~7MB、无需 clone 源码）。如需对跨文件调用链做深度验证，可切换为 `REVIEW_ENGINE=fx`（使用 [vercel-labs/fx](https://github.com/vercel-labs/fx) 只读浅克隆审查，仍由 Go 外壳负责 GitHub App 鉴权、轮询去重与 Devin 风行内评论）：

1. 下载静态版 `fx` 到仓库根目录（与 `Dockerfile.fx` 同级）；若启用修复提交自动审批（`REVIEW_AUTO_APPROVE_FIX=true`），再将 Open Code Review 原生静态二进制（`@alibaba-group/ocr-linux-x64` 的 `bin/opencodereview`）复制为仓库根目录下的 `ocr`。
2. 构建镜像：`docker build -f Dockerfile.fx -t pr-review-bot:fx .`
3. 在 `.env` 设置 `REVIEW_ENGINE=fx`（可选 `FX_TIMEOUT_SECONDS=480`、`FX_MIN_DIFF_CHARS=0`），并将容器 `mem_limit` 调至 `512m`、`tmpfs` 调至 `/tmp:size=512m,nosuid`（不要加 `noexec`）。

安全边界：Go 父进程使用单次 `GIT_CONFIG_*` 请求头浅克隆后立即移除 remote 并设为只读；`fx` 子进程使用白名单环境变量，完全隔离 GitHub 令牌与 App 私钥。

## 常用参数

- `--once`：仅执行一轮轮询后退出
- `--review-pr owner/repo#123`：手动审查指定 PR
- `--since <sha>`：配合 `--review-pr` 使用，指定上次已审 commit SHA 执行增量复审
- `--model <name>`：临时覆盖审查模型
- `--dry-run`：仅输出审查结果，不发表或更新 GitHub 评论

## 环境变量说明

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `REVIEW_ENGINE` | `llm` | 审查内核：`llm`（两步流水线）或 `fx`（Agent Loop，需 `Dockerfile.fx`） |
| `FX_BINARY` | `fx` | `fx` 可执行文件路径 |
| `FX_TIMEOUT_SECONDS` | `480` | 单次 `fx` 审查超时（秒，最小 60） |
| `FX_MIN_DIFF_CHARS` | `0` | `fx` 模式下低于该字符数的小 PR 走快通道 `llm`（0 = 全走 `fx`） |
| `FX_MAX_STEPS` | `12` | `fx` 模式最大 LLM 回合数上限（0 = 不限制；单回合可并行调用多个工具） |
| `REVIEW_INCREMENTAL` | `true` | 同一 PR 追加提交时优先只审增量 diff（自动识别变基/合并提交并回退全量） |
| `REVIEW_AUTO_APPROVE_FIX` | `false` | 修复提交自动审批：上次审查有遗留问题时，用 Open Code Review (`ocr`) 复审 `prevSHA..headSHA`，仅当 OCR 完整审完且零评论时自动提交 GitHub `APPROVE` 审查，否则回退常规 `fx` 审查 |
| `OCR_BINARY` | `ocr` | Open Code Review 可执行文件路径（`Dockerfile.fx` 默认 `/usr/local/bin/ocr`） |
| `OCR_TIMEOUT_SECONDS` | `600` | 单次 OCR fix 复审超时（秒，最小 60） |
| `OCR_EFFORT` | 空 | OCR 评审投入档位：`low` / `medium` / `high`（空 = OCR 默认 `medium`） |
| `OCR_API_BASE` | 同 `REVIEW_API_BASE` | OCR 使用的 OpenAI 兼容网关基地址（可选独立配置） |
| `OCR_API_KEY` | 同 `REVIEW_API_KEY` | OCR 使用的网关 API Key |
| `OCR_MODEL` | 同 `REVIEW_MODEL` | OCR 使用的模型名 |
| `OCR_HOME` | 空 | 可选：OCR 会话持久化目录（如 `/data/ocr`，便于 `ocr viewer` 查看历史会话） |
| `GITHUB_CLONE_BASE` | `https://github.com` | 浅克隆仓库基地址 |
| `GITHUB_APP_ID` | 空 | GitHub App ID（与私钥同时配置时启用 App 模式） |
| `GITHUB_APP_INSTALLATION_ID` | 空 | 可选：安装 ID；留空时按 `GITHUB_OWNER` 自动匹配 |
| `GITHUB_APP_PRIVATE_KEY_FILE` | 空 | GitHub App `.pem` 私钥文件路径（支持 PKCS#1 / PKCS#8 RSA） |
| `GITHUB_APP_PRIVATE_KEY` | 空 | 内联 PEM 私钥（换行用 `\n` 转义，二选一） |
| `GITHUB_TOKEN` | 必填* | PAT 模式令牌（未配置 GitHub App 时必填；建议最小权限：Metadata read + Pull requests read/write） |
| `GITHUB_OWNER` | 必填* | 扫描账号名下所有未归档仓库，支持逗号分隔多个账号/Org（如 `my-org,my-user`） |
| `ALLOWED_REPOS` | 空 | 逗号分隔白名单；非空时优先于 `GITHUB_OWNER` |
| `IGNORE_REPOS` | 空 | 逗号分隔黑名单 |
| `REVIEW_API_BASE` | 必填 | OpenAI 兼容网关基地址，如 `https://api.example.com/v1` |
| `REVIEW_API_KEY` | 必填 | 网关 API Key |
| `REVIEW_MODEL` | `gpt-4o-mini` | 默认快模型（小 diff） |
| `REVIEW_MODEL_DEEP` | 同 `REVIEW_MODEL` | 深审模型（过滤后 diff ≥ `REVIEW_DEEP_THRESHOLD` 时切换） |
| `REVIEW_VERIFY_PASS` | `true` | 是否开启二次复核去误报（仅初审发现问题时触发） |
| `REVIEW_VERIFY_MODEL` | 同 `REVIEW_MODEL_DEEP` | 二次复核模型 |
| `REVIEW_LOAD_REPO_RULES` | `true` | 自动读取目标仓库 base 分支的 `REVIEW.md` / `.github/REVIEW.md` / `AGENTS.md` / `CLAUDE.md` |
| `REVIEW_MAX_FINDINGS` | `6` | 单个 PR 最多发表的问题数 |
| `REVIEW_FALLBACK_MODEL` | 空 | 可选备选模型（主模型报错时回落一次） |
| `REVIEW_SEND_SAMPLING_PARAMS` | `false` | 是否发送 `temperature`/`max_tokens`（部分推理模型/网关拒绝） |
| `POLL_INTERVAL_SECONDS` | `30` | 轮询间隔（最小 10 秒） |
| `MAX_REVIEWS_PER_POLL` | `5` | 每轮最多审查 PR 数 |
| `REVIEW_DEEP_THRESHOLD` | `8000` | 切换深审模型的 diff 字符数阈值 |
| `REVIEW_MAX_DIFF_CHARS` | `60000` | 单次送审的最大 diff 字符数 |
| `REVIEW_EXISTING_ON_START` | `false` | 首次空状态启动是否审查存量 PR |
| `ALLOW_FORK_PRS` | `false` | 是否允许审查外部 fork PR |
| `REVIEW_DRAFTS` | `false` | 是否审查 Draft PR |
| `REVIEW_SYSTEM_PROMPT_FILE` | 空 | 可选：挂载自定义提示词文件 |
| `STATE_PATH` | `/data/state.json` | 轮询去重状态文件路径 |

## 开发测试与静态构建

```bash
gofmt -l .
go vet ./...
go test -race -v ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o pr-review-bot .
```

## License

MIT
