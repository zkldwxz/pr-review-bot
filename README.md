# pr-review-bot

轻量、独立、零第三方依赖的 GitHub PR 自动代码审查机器人。

- **纯 Go 标准库 + `FROM scratch` 镜像**：零外部依赖、无 shell、无包管理器，编译后静态二进制运行在极小只读容器内（内存上限 64MB）。
- **主动轮询模式**：无需开放公网端口或配置 Webhook，覆盖个人账号下全部未归档私有/公开仓库，不侵入任何业务仓库。
- **OpenAI 兼容接口**：直接对接 CLIProxyAPI、new-api、LiteLLM、vLLM 等任意 `/v1/chat/completions` 网关。
- **低噪音与幂等**：自动过滤锁文件与生成物；按 `(repo#pr, head_sha)` 去重；原地更新同一条带 `<!-- pr-review-bot -->` 标记的评论；首次启动默认只建基线不刷存量 PR。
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

## 常用参数

- `--once`：仅执行一轮轮询后退出
- `--review-pr owner/repo#123`：手动审查指定 PR
- `--model <name>`：临时覆盖审查模型
- `--dry-run`：仅输出审查结果，不发表或更新 GitHub 评论

## 环境变量说明

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `GITHUB_TOKEN` | 必填 | GitHub PAT（建议最小权限：Metadata read + Pull requests read/write） |
| `GITHUB_OWNER` | 必填* | 扫描该账号名下所有未归档仓库（或用 `ALLOWED_REPOS` 显式指定） |
| `ALLOWED_REPOS` | 空 | 逗号分隔白名单；非空时优先于 `GITHUB_OWNER` |
| `IGNORE_REPOS` | 空 | 逗号分隔黑名单 |
| `REVIEW_API_BASE` | 必填 | OpenAI 兼容网关基地址，如 `https://api.example.com/v1` |
| `REVIEW_API_KEY` | 必填 | 网关 API Key |
| `REVIEW_MODEL` | `gpt-4o-mini` | 默认快模型（小 diff） |
| `REVIEW_MODEL_DEEP` | 同 `REVIEW_MODEL` | 深审模型（过滤后 diff ≥ `REVIEW_DEEP_THRESHOLD` 时切换） |
| `REVIEW_FALLBACK_MODEL` | 空 | 可选备选模型（主模型报错时回落一次） |
| `REVIEW_SEND_SAMPLING_PARAMS` | `false` | 是否发送 `temperature`/`max_tokens`（部分推理模型/网关拒绝） |
| `POLL_INTERVAL_SECONDS` | `60` | 轮询间隔（最小 15 秒） |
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
