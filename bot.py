#!/usr/bin/env python3
"""轻量自托管 GitHub PR 自动审查机器人（轮询模式，纯 Python 3 标准库，零外部依赖）。"""

from __future__ import annotations

import argparse
import json
import os
import re
import signal
import sys
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable

COMMENT_MARKER = "<!-- pr-review-bot -->"

SKIP_BASENAMES = frozenset({
    "package-lock.json",
    "bun.lock",
    "bun.lockb",
    "pnpm-lock.yaml",
    "yarn.lock",
    "go.sum",
    "Cargo.lock",
    "uv.lock",
    "poetry.lock",
})
SKIP_SUFFIXES = (
    ".min.js",
    ".min.css",
    ".map",
    ".svg",
    ".png",
    ".jpg",
    ".jpeg",
    ".webp",
    ".gif",
    ".ico",
    ".pdf",
    ".woff",
    ".woff2",
)
SKIP_PATH_PARTS = ("/dist/", "/build/", "/node_modules/", "/vendor/")

DEFAULT_SYSTEM_PROMPT = """你是一名严谨的高级代码审查工程师，用简体中文输出结论。
只关注真实问题：逻辑 Bug、边界条件、安全漏洞、并发/竞态、资源泄漏、破坏性回归、错误吞没或与 CI/部署不兼容之处。
不要挑剔纯格式、命名偏好、注释风格等无关紧要的细节。

输出格式要求：
1. 若未发现需要修改的实质性问题，第一行写：`未发现明显问题`，并简短说明检查范围即可。
2. 若发现问题，按严重度（🔴 严重 / 🟡 一般）逐条列出：文件路径、行号或位置、具体触发场景、影响与修复建议。
3. 保持精炼直接，不复述整个 diff。"""

_STOP = threading.Event()


def log(msg: str) -> None:
    """输出带 UTC 时间戳的单行日志，刷新缓冲便于容器日志实时可见。"""
    ts = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    print(f"[{ts}] {msg}", flush=True)


def parse_bool(value: str | None, default: bool = False) -> bool:
    """解析环境变量布尔值。"""
    if value is None or not value.strip():
        return default
    return value.strip().lower() in {"1", "true", "yes", "on"}


def parse_csv(value: str | None) -> list[str]:
    """解析逗号分隔的字符串列表并去空去重。"""
    if not value:
        return []
    seen: list[str] = []
    for raw in value.split(","):
        item = raw.strip()
        if item and item not in seen:
            seen.append(item)
    return seen


@dataclass(frozen=True)
class Config:
    """机器人运行时配置，全部来自环境变量或 CLI 参数。"""

    github_token: str
    github_owner: str
    github_api_base: str
    allowed_repos: frozenset[str]
    ignore_repos: frozenset[str]
    allow_forks: bool
    review_drafts: bool
    review_existing_on_start: bool
    poll_interval: int
    max_reviews_per_poll: int
    state_path: Path

    llm_api_base: str
    llm_api_key: str
    llm_model_fast: str
    llm_model_deep: str
    llm_model_fallback: str
    llm_deep_threshold: int
    llm_max_diff_chars: int
    llm_send_sampling_params: bool
    llm_timeout: int
    user_agent: str
    system_prompt: str

    @classmethod
    def from_env(cls) -> "Config":
        """从环境变量加载配置并做最小必要校验。"""
        github_token = os.environ.get("GITHUB_TOKEN", "").strip()
        github_owner = os.environ.get("GITHUB_OWNER", "").strip()
        llm_api_base = os.environ.get("REVIEW_API_BASE", "").strip().rstrip("/")
        llm_api_key = os.environ.get("REVIEW_API_KEY", "").strip()
        allowed = frozenset(r.lower() for r in parse_csv(os.environ.get("ALLOWED_REPOS")))
        ignored = frozenset(r.lower() for r in parse_csv(os.environ.get("IGNORE_REPOS")))

        missing = []
        if not github_token:
            missing.append("GITHUB_TOKEN")
        if not github_owner and not allowed:
            missing.append("GITHUB_OWNER (or ALLOWED_REPOS)")
        if not llm_api_base:
            missing.append("REVIEW_API_BASE")
        if not llm_api_key:
            missing.append("REVIEW_API_KEY")
        if missing:
            raise ValueError(f"缺少必要环境变量: {', '.join(missing)}")

        if not (llm_api_base.startswith("https://") or llm_api_base.startswith("http://")):
            raise ValueError("REVIEW_API_BASE 必须以 http:// 或 https:// 开头")

        prompt_file = os.environ.get("REVIEW_SYSTEM_PROMPT_FILE", "").strip()
        if prompt_file:
            system_prompt = Path(prompt_file).read_text(encoding="utf-8").strip() or DEFAULT_SYSTEM_PROMPT
        else:
            system_prompt = os.environ.get("REVIEW_SYSTEM_PROMPT", "").strip() or DEFAULT_SYSTEM_PROMPT

        return cls(
            github_token=github_token,
            github_owner=github_owner,
            github_api_base=(os.environ.get("GITHUB_API_BASE", "https://api.github.com").strip() or "https://api.github.com").rstrip("/"),
            allowed_repos=allowed,
            ignore_repos=ignored,
            allow_forks=parse_bool(os.environ.get("ALLOW_FORK_PRS"), False),
            review_drafts=parse_bool(os.environ.get("REVIEW_DRAFTS"), False),
            review_existing_on_start=parse_bool(os.environ.get("REVIEW_EXISTING_ON_START"), False),
            poll_interval=max(15, int(os.environ.get("POLL_INTERVAL_SECONDS", "60"))),
            max_reviews_per_poll=max(1, int(os.environ.get("MAX_REVIEWS_PER_POLL", "5"))),
            state_path=Path(os.environ.get("STATE_PATH", "/data/state.json")),
            llm_api_base=llm_api_base,
            llm_api_key=llm_api_key,
            llm_model_fast=os.environ.get("REVIEW_MODEL", "gpt-4o-mini").strip() or "gpt-4o-mini",
            llm_model_deep=os.environ.get("REVIEW_MODEL_DEEP", "").strip() or os.environ.get("REVIEW_MODEL", "gpt-4o-mini").strip() or "gpt-4o-mini",
            llm_model_fallback=os.environ.get("REVIEW_FALLBACK_MODEL", "").strip(),
            llm_deep_threshold=max(1000, int(os.environ.get("REVIEW_DEEP_THRESHOLD", "8000"))),
            llm_max_diff_chars=max(2000, int(os.environ.get("REVIEW_MAX_DIFF_CHARS", "60000"))),
            # 部分 OpenAI 兼容代理/推理模型拒绝 temperature/max_tokens，默认不发送。
            llm_send_sampling_params=parse_bool(os.environ.get("REVIEW_SEND_SAMPLING_PARAMS"), False),
            llm_timeout=max(15, int(os.environ.get("REVIEW_TIMEOUT_SECONDS", "120"))),
            user_agent=os.environ.get("USER_AGENT", "pr-review-bot/1.0").strip() or "pr-review-bot/1.0",
            system_prompt=system_prompt,
        )


def should_skip_file(path: str) -> bool:
    """判断路径是否为锁文件、生成物或二进制资源。"""
    norm = "/" + path.lstrip("./")
    base = Path(path).name
    if base in SKIP_BASENAMES:
        return True
    if base.lower().endswith(SKIP_SUFFIXES):
        return True
    return any(part in norm for part in SKIP_PATH_PARTS)


def filter_diff(raw_diff: str) -> tuple[str, list[str], list[str]]:
    """按文件切分 unified diff，过滤噪音文件并返回 (过滤后 diff, 保留列表, 忽略列表)。"""
    chunks = re.split(r"(?=^diff --git )", raw_diff, flags=re.MULTILINE)
    kept_chunks: list[str] = []
    kept_files: list[str] = []
    skipped_files: list[str] = []

    for chunk in chunks:
        if not chunk.strip():
            continue
        m = re.match(r"^diff --git a/(.+?) b/(.+?)$", chunk, flags=re.MULTILINE)
        path = m.group(2) if m else ""
        if path and should_skip_file(path):
            skipped_files.append(path)
            continue
        kept_chunks.append(chunk)
        if path:
            kept_files.append(path)

    return "".join(kept_chunks), kept_files, skipped_files


def select_model(cfg: Config, filtered_diff_len: int, override: str = "") -> str:
    """按 diff 体积选择快速或深审模型。"""
    if override.strip():
        return override.strip()
    if filtered_diff_len >= cfg.llm_deep_threshold:
        return cfg.llm_model_deep
    return cfg.llm_model_fast


def is_reviewable_pr(cfg: Config, repo_full_name: str, pr: dict[str, Any]) -> tuple[bool, str]:
    """检查 PR 是否满足白名单、非草稿、同仓安全约束。"""
    repo_key = repo_full_name.lower()
    if repo_key in cfg.ignore_repos:
        return False, "ignored_repo"
    if cfg.allowed_repos and repo_key not in cfg.allowed_repos:
        return False, "not_in_allowlist"
    if not cfg.allowed_repos and cfg.github_owner:
        owner = repo_full_name.split("/", 1)[0].lower()
        if owner != cfg.github_owner.lower():
            return False, "owner_mismatch"
    if pr.get("state") != "open":
        return False, "not_open"
    if pr.get("draft") and not cfg.review_drafts:
        return False, "draft"
    head_repo = ((pr.get("head") or {}).get("repo") or {}).get("full_name") or ""
    base_repo = ((pr.get("base") or {}).get("repo") or {}).get("full_name") or repo_full_name
    if not cfg.allow_forks and (not head_repo or head_repo.lower() != base_repo.lower()):
        return False, "fork_pr"
    return True, ""


def load_state(path: Path) -> tuple[dict[str, str], bool]:
    """读取已审查记录，返回 (映射, 是否首次初始化无状态文件)。"""
    if not path.exists():
        return {}, True
    data = json.loads(path.read_text(encoding="utf-8"))
    reviewed = data.get("reviewed")
    if not isinstance(reviewed, dict):
        raise ValueError(f"状态文件格式无效: {path}")
    return {str(k): str(v) for k, v in reviewed.items()}, False


def save_state(path: Path, reviewed: dict[str, str]) -> None:
    """以原子替换与 0600 权限落盘审查状态。"""
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + ".tmp")
    payload = json.dumps({"version": 1, "reviewed": dict(sorted(reviewed.items()))}, indent=2, ensure_ascii=False)
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(payload)
            fh.write("\n")
    except Exception:
        tmp.unlink(missing_ok=True)
        raise
    os.replace(tmp, path)


class GitHubClient:
    """纯标准库 GitHub REST API 客户端。"""

    def __init__(self, api_base: str, token: str, user_agent: str) -> None:
        self.api_base = api_base.rstrip("/")
        self.token = token
        self.user_agent = user_agent

    def request(
        self,
        method: str,
        path: str,
        *,
        payload: dict[str, Any] | None = None,
        accept: str = "application/vnd.github+json",
    ) -> str:
        url = path if path.startswith("http") else f"{self.api_base}/{path.lstrip('/')}"
        data = json.dumps(payload).encode("utf-8") if payload is not None else None
        headers = {
            "Authorization": f"Bearer {self.token}",
            "Accept": accept,
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": self.user_agent,
        }
        if data is not None:
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                return resp.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace")[:300]
            raise RuntimeError(f"GitHub API {method} {path} 失败 HTTP {exc.code}: {body}") from exc

    def list_repos(self, cfg: Config) -> list[str]:
        """列出需要轮询的未归档仓库。"""
        if cfg.allowed_repos:
            repos = sorted(cfg.allowed_repos)
        else:
            repos = []
            for page in range(1, 21):
                # /user/repos?affiliation=owner 可覆盖个人账号下的私有仓库。
                items = json.loads(self.request("GET", f"user/repos?affiliation=owner&per_page=100&page={page}"))
                if not isinstance(items, list) or not items:
                    break
                for item in items:
                    if item.get("archived"):
                        continue
                    full_name = item.get("full_name") or ""
                    owner = full_name.split("/", 1)[0].lower()
                    if full_name and owner == cfg.github_owner.lower():
                        repos.append(full_name)
                if len(items) < 100:
                    break
        return [r for r in repos if r.lower() not in cfg.ignore_repos]

    def list_open_prs(self, repo: str) -> list[dict[str, Any]]:
        """列出仓库当前打开的 PR（最多前 100 条）。"""
        items = json.loads(self.request("GET", f"repos/{repo}/pulls?state=open&per_page=100&sort=updated&direction=desc"))
        return items if isinstance(items, list) else []

    def get_pr(self, repo: str, number: int) -> dict[str, Any]:
        return json.loads(self.request("GET", f"repos/{repo}/pulls/{number}"))

    def get_pr_diff(self, repo: str, number: int) -> str:
        return self.request("GET", f"repos/{repo}/pulls/{number}", accept="application/vnd.github.v3.diff")

    def upsert_pr_comment(self, repo: str, number: int, body: str) -> str:
        """原地更新带标记的既有评论，避免每次 push 重复刷屏。"""
        existing_id = None
        for page in range(1, 11):
            items = json.loads(self.request("GET", f"repos/{repo}/issues/{number}/comments?per_page=100&page={page}"))
            if not isinstance(items, list) or not items:
                break
            for item in items:
                if COMMENT_MARKER in (item.get("body") or ""):
                    existing_id = item.get("id")
                    break
            if existing_id is not None or len(items) < 100:
                break

        if existing_id is not None:
            self.request("PATCH", f"repos/{repo}/issues/comments/{existing_id}", payload={"body": body})
            return f"updated:{existing_id}"
        self.request("POST", f"repos/{repo}/issues/{number}/comments", payload={"body": body})
        return "created"


def call_openai_compatible(cfg: Config, model: str, user_prompt: str) -> str:
    """调用 OpenAI 兼容 /chat/completions 接口。"""
    url = f"{cfg.llm_api_base}/chat/completions"
    payload: dict[str, Any] = {
        "model": model,
        "messages": [
            {"role": "system", "content": cfg.system_prompt},
            {"role": "user", "content": user_prompt},
        ],
    }
    if cfg.llm_send_sampling_params:
        payload["temperature"] = 0
        payload["max_tokens"] = 2048

    req = urllib.request.Request(
        url,
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {cfg.llm_api_key}",
            "Content-Type": "application/json",
            "User-Agent": cfg.user_agent,
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=cfg.llm_timeout) as resp:
            data = json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace")[:300]
        raise RuntimeError(f"LLM HTTP {exc.code}: {body}") from exc

    choices = data.get("choices") or []
    if not choices:
        raise RuntimeError("LLM 返回空 choices")
    content = (choices[0].get("message") or {}).get("content") or ""
    if not content.strip():
        raise RuntimeError("LLM 返回空审查内容")
    return content.strip()


def build_comment_body(
    model: str,
    sha: str,
    review_text: str,
    kept_count: int,
    skipped_count: int,
    truncated: bool,
    max_diff_chars: int,
) -> str:
    """生成带标记与精简元数据的 PR 审查评论正文。"""
    meta = f"commit `{sha[:7]}` · 已审查 {kept_count} 个文件"
    if skipped_count:
        meta += f"，忽略 {skipped_count} 个锁文件/生成物"
    if truncated:
        meta += f"，diff 截断至 {max_diff_chars} 字符"
    return f"{COMMENT_MARKER}\n### AI 代码审查（`{model}`）\n\n{review_text}\n\n<sub>{meta}</sub>"


def review_pr(
    cfg: Config,
    gh: GitHubClient,
    repo: str,
    pr: dict[str, Any],
    *,
    model_override: str = "",
    dry_run: bool = False,
    llm_call: Callable[[Config, str, str], str] = call_openai_compatible,
) -> str:
    """审查单个 PR 并发表/更新评论，返回所用模型或 skipped。"""
    number = int(pr["number"])
    sha = str((pr.get("head") or {}).get("sha") or "")
    raw_diff = gh.get_pr_diff(repo, number)
    filtered_diff, kept_files, skipped_files = filter_diff(raw_diff)

    if not filtered_diff.strip():
        note = (
            f"{COMMENT_MARKER}\n### AI 代码审查\n\n"
            f"本次 PR 仅包含锁文件/生成物或资源文件（忽略 {len(skipped_files)} 个文件），无需代码审查。\n\n"
            f"<sub>commit `{sha[:7]}`</sub>"
        )
        if dry_run:
            print(note)
        else:
            gh.upsert_pr_comment(repo, number, note)
        return "skipped"

    truncated = False
    if len(filtered_diff) > cfg.llm_max_diff_chars:
        filtered_diff = filtered_diff[: cfg.llm_max_diff_chars]
        truncated = True

    model = select_model(cfg, len(filtered_diff), model_override)
    title = pr.get("title") or ""
    body = (pr.get("body") or "")[:2000]
    parts = [
        f"仓库：{repo}#{number}",
        f"PR 标题：{title}",
        f"PR 描述：\n{body}" if body.strip() else "PR 描述：（无）",
        f"待审查文件（{len(kept_files)}）：{', '.join(kept_files[:40])}",
    ]
    if skipped_files:
        parts.append(f"已忽略锁文件/生成物（{len(skipped_files)}）：{', '.join(skipped_files[:20])}")
    if truncated:
        parts.append(f"注意：diff 超过 {cfg.llm_max_diff_chars} 字符已截断，请仅基于可见部分给出结论。")
    parts.append(f"\n```diff\n{filtered_diff}\n```")
    user_prompt = "\n\n".join(parts)

    try:
        review_text = llm_call(cfg, model, user_prompt)
    except Exception as primary_err:
        if not cfg.llm_model_fallback or cfg.llm_model_fallback == model:
            raise
        log(f"{repo}#{number} 主模型 {model} 失败，尝试备选 {cfg.llm_model_fallback}: {primary_err}")
        model = cfg.llm_model_fallback
        review_text = llm_call(cfg, model, user_prompt)

    comment = build_comment_body(
        model, sha, review_text, len(kept_files), len(skipped_files), truncated, cfg.llm_max_diff_chars
    )
    if dry_run:
        print(comment)
    else:
        action = gh.upsert_pr_comment(repo, number, comment)
        log(f"{repo}#{number}@{sha[:7]} 审查完成（{model}, {action}）")
    return model


def poll_once(
    cfg: Config,
    gh: GitHubClient,
    reviewed: dict[str, str],
    first_boot: bool,
    *,
    llm_call: Callable[[Config, str, str], str] = call_openai_compatible,
) -> int:
    """执行一轮全仓 PR 扫描；首次空状态且未开 REVIEW_EXISTING_ON_START 时只建立基线不刷旧 PR。"""
    repos = gh.list_repos(cfg)
    seed_only = first_boot and not cfg.review_existing_on_start
    processed = 0
    dirty = False

    for repo in repos:
        if _STOP.is_set():
            break
        try:
            prs = gh.list_open_prs(repo)
        except Exception as exc:
            log(f"拉取 {repo} PR 列表失败: {exc}")
            continue

        for pr in prs:
            if _STOP.is_set():
                break
            ok, _reason = is_reviewable_pr(cfg, repo, pr)
            if not ok:
                continue
            number = int(pr["number"])
            sha = str((pr.get("head") or {}).get("sha") or "")
            if not sha:
                continue
            key = f"{repo}#{number}"
            if reviewed.get(key) == sha:
                continue

            if seed_only:
                reviewed[key] = sha
                dirty = True
                continue

            if processed >= cfg.max_reviews_per_poll:
                break
            try:
                review_pr(cfg, gh, repo, pr, llm_call=llm_call)
                reviewed[key] = sha
                dirty = True
                processed += 1
                save_state(cfg.state_path, reviewed)
                dirty = False
            except Exception as exc:
                log(f"审查 {key}@{sha[:7]} 失败（下次重试）: {exc}")

    if seed_only:
        save_state(cfg.state_path, reviewed)
        log(f"首次启动已建立基线（扫描 {len(repos)} 个仓库，登记 {len(reviewed)} 个存量 PR，跳过历史刷屏）")
    elif dirty:
        save_state(cfg.state_path, reviewed)
    return processed


def _handle_signal(_signum: int, _frame: Any) -> None:
    _STOP.set()


def parse_pr_ref(ref: str) -> tuple[str, int]:
    """解析 owner/repo#123 形态的 PR 引用。"""
    m = re.fullmatch(r"([^/\s]+/[^#\s]+)#(\d+)", ref.strip())
    if not m:
        raise ValueError(f"无效的 PR 引用（期望 owner/repo#123）: {ref}")
    return m.group(1), int(m.group(2))


def main() -> int:
    parser = argparse.ArgumentParser(description="轻量自托管 GitHub PR 审查机器人（轮询模式）")
    parser.add_argument("--once", action="store_true", help="只执行一轮扫描后退出")
    parser.add_argument("--review-pr", default="", help="手动审查单个 PR，格式 owner/repo#123")
    parser.add_argument("--model", default="", help="手动审查时覆盖模型名")
    parser.add_argument("--dry-run", action="store_true", help="配合 --review-pr 使用，只打印不评论")
    args = parser.parse_args()

    cfg = Config.from_env()
    gh = GitHubClient(cfg.github_api_base, cfg.github_token, cfg.user_agent)

    if args.review_pr:
        repo, number = parse_pr_ref(args.review_pr)
        pr = gh.get_pr(repo, number)
        sha = str((pr.get("head") or {}).get("sha") or "")
        review_pr(cfg, gh, repo, pr, model_override=args.model, dry_run=args.dry_run)
        if not args.dry_run and sha:
            reviewed, _ = load_state(cfg.state_path)
            reviewed[f"{repo}#{number}"] = sha
            save_state(cfg.state_path, reviewed)
        return 0

    signal.signal(signal.SIGTERM, _handle_signal)
    signal.signal(signal.SIGINT, _handle_signal)

    reviewed, first_boot = load_state(cfg.state_path)
    log(
        f"启动 pr-review-bot：owner={cfg.github_owner or '*'} "
        f"fast={cfg.llm_model_fast} deep={cfg.llm_model_deep} "
        f"interval={cfg.poll_interval}s allow_forks={cfg.allow_forks} "
        f"existing_on_start={cfg.review_existing_on_start}"
    )

    while not _STOP.is_set():
        try:
            count = poll_once(cfg, gh, reviewed, first_boot)
            first_boot = False
            if count:
                log(f"本轮完成审查 {count} 个 PR")
        except Exception as exc:
            log(f"轮询异常: {exc}")
        if args.once:
            break
        _STOP.wait(cfg.poll_interval)

    log("收到停止信号，退出。")
    return 0


if __name__ == "__main__":
    sys.exit(main())
