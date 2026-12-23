"""pr-review-bot 离线单元测试（纯标准库 unittest）。"""

from __future__ import annotations

import json
import tempfile
import unittest
from pathlib import Path
from typing import Any

import bot


def make_cfg(tmp: Path, **overrides: Any) -> bot.Config:
    defaults: dict[str, Any] = {
        "github_token": "test-token",
        "github_owner": "demo",
        "github_api_base": "https://api.github.com",
        "allowed_repos": frozenset(),
        "ignore_repos": frozenset(),
        "allow_forks": False,
        "review_drafts": False,
        "review_existing_on_start": False,
        "poll_interval": 60,
        "max_reviews_per_poll": 5,
        "state_path": tmp / "state.json",
        "llm_api_base": "https://api.example.com/v1",
        "llm_api_key": "test-key",
        "llm_model_fast": "fast-model",
        "llm_model_deep": "deep-model",
        "llm_model_fallback": "",
        "llm_deep_threshold": 500,
        "llm_max_diff_chars": 5000,
        "llm_send_sampling_params": False,
        "llm_timeout": 30,
        "user_agent": "pr-review-bot-test/1.0",
        "system_prompt": "sys",
    }
    defaults.update(overrides)
    return bot.Config(**defaults)


class FakeGitHub:
    def __init__(self, repos: list[str], prs: dict[str, list[dict[str, Any]]], diffs: dict[str, str]) -> None:
        self.repos = repos
        self.prs = prs
        self.diffs = diffs
        self.comments: list[tuple[str, int, str]] = []

    def list_repos(self, _cfg: bot.Config) -> list[str]:
        return list(self.repos)

    def list_open_prs(self, repo: str) -> list[dict[str, Any]]:
        return list(self.prs.get(repo, []))

    def get_pr_diff(self, repo: str, number: int) -> str:
        return self.diffs[f"{repo}#{number}"]

    def upsert_pr_comment(self, repo: str, number: int, body: str) -> str:
        self.comments.append((repo, number, body))
        return "created"


def make_pr(number: int, sha: str, repo: str = "demo/app", head_repo: str | None = None, draft: bool = False) -> dict[str, Any]:
    return {
        "number": number,
        "state": "open",
        "draft": draft,
        "title": f"PR {number}",
        "body": "desc",
        "head": {"sha": sha, "repo": {"full_name": head_repo if head_repo is not None else repo}},
        "base": {"repo": {"full_name": repo}},
    }


class BotTest(unittest.TestCase):
    def test_filter_diff_skips_lockfiles_and_assets(self) -> None:
        raw = (
            "diff --git a/web/package-lock.json b/web/package-lock.json\n+junk\n"
            "diff --git a/web/dist/app.js b/web/dist/app.js\n+minified\n"
            "diff --git a/assets/logo.png b/assets/logo.png\nBinary\n"
            "diff --git a/src/app.py b/src/app.py\n+print(1)\n"
        )
        kept, kept_files, skipped_files = bot.filter_diff(raw)
        self.assertEqual(kept_files, ["src/app.py"])
        self.assertEqual(skipped_files, ["web/package-lock.json", "web/dist/app.js", "assets/logo.png"])
        self.assertIn("print(1)", kept)
        self.assertNotIn("junk", kept)

    def test_is_reviewable_pr_blocks_forks_drafts_and_ignored(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            cfg = make_cfg(Path(d), ignore_repos=frozenset({"demo/ignored"}))
            self.assertEqual(bot.is_reviewable_pr(cfg, "demo/app", make_pr(1, "aaa")), (True, ""))
            self.assertEqual(bot.is_reviewable_pr(cfg, "demo/app", make_pr(2, "aaa", head_repo="evil/app")), (False, "fork_pr"))
            self.assertEqual(bot.is_reviewable_pr(cfg, "demo/app", make_pr(3, "aaa", draft=True)), (False, "draft"))
            self.assertEqual(bot.is_reviewable_pr(cfg, "demo/ignored", make_pr(4, "aaa")), (False, "ignored_repo"))
            self.assertEqual(bot.is_reviewable_pr(cfg, "other/app", make_pr(5, "aaa", repo="other/app")), (False, "owner_mismatch"))

    def test_select_model_by_diff_size(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            cfg = make_cfg(Path(d), llm_deep_threshold=100)
            self.assertEqual(bot.select_model(cfg, 99), "fast-model")
            self.assertEqual(bot.select_model(cfg, 100), "deep-model")
            self.assertEqual(bot.select_model(cfg, 100, override="custom"), "custom")

    def test_first_boot_seeds_baseline_without_commenting(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            cfg = make_cfg(Path(d), review_existing_on_start=False)
            gh = FakeGitHub(
                repos=["demo/app"],
                prs={"demo/app": [make_pr(1, "sha1")]},
                diffs={"demo/app#1": "diff --git a/a.py b/a.py\n+x = 1\n"},
            )
            calls: list[str] = []

            def fake_llm(_cfg: bot.Config, model: str, _prompt: str) -> str:
                calls.append(model)
                return "未发现明显问题"

            reviewed: dict[str, str] = {}
            count = bot.poll_once(cfg, gh, reviewed, first_boot=True, llm_call=fake_llm)
            self.assertEqual(count, 0)
            self.assertEqual(calls, [])
            self.assertEqual(gh.comments, [])
            self.assertEqual(reviewed, {"demo/app#1": "sha1"})
            loaded, first = bot.load_state(cfg.state_path)
            self.assertFalse(first)
            self.assertEqual(loaded, {"demo/app#1": "sha1"})

    def test_reviews_new_sha_once_and_deduplicates(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            cfg = make_cfg(Path(d))
            gh = FakeGitHub(
                repos=["demo/app"],
                prs={"demo/app": [make_pr(2, "sha2")]},
                diffs={"demo/app#2": "diff --git a/a.py b/a.py\n+return 1\n"},
            )
            calls: list[str] = []

            def fake_llm(_cfg: bot.Config, model: str, _prompt: str) -> str:
                calls.append(model)
                return "未发现明显问题"

            reviewed: dict[str, str] = {}
            self.assertEqual(bot.poll_once(cfg, gh, reviewed, first_boot=False, llm_call=fake_llm), 1)
            self.assertEqual(bot.poll_once(cfg, gh, reviewed, first_boot=False, llm_call=fake_llm), 0)
            self.assertEqual(calls, ["fast-model"])
            self.assertEqual(len(gh.comments), 1)
            self.assertIn(bot.COMMENT_MARKER, gh.comments[0][2])

            gh.prs["demo/app"] = [make_pr(2, "sha3")]
            self.assertEqual(bot.poll_once(cfg, gh, reviewed, first_boot=False, llm_call=fake_llm), 1)
            self.assertEqual(len(gh.comments), 2)

    def test_fallback_model_on_primary_failure(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            cfg = make_cfg(Path(d), llm_model_fallback="backup-model")
            gh = FakeGitHub(
                repos=["demo/app"],
                prs={"demo/app": [make_pr(3, "sha3")]},
                diffs={"demo/app#3": "diff --git a/a.py b/a.py\n+ok\n"},
            )
            seen: list[str] = []

            def fake_llm(_cfg: bot.Config, model: str, _prompt: str) -> str:
                seen.append(model)
                if model == "fast-model":
                    raise RuntimeError("boom")
                return "备用模型通过"

            used = bot.review_pr(cfg, gh, "demo/app", make_pr(3, "sha3"), llm_call=fake_llm)
            self.assertEqual(used, "backup-model")
            self.assertEqual(seen, ["fast-model", "backup-model"])

    def test_parse_pr_ref(self) -> None:
        self.assertEqual(bot.parse_pr_ref("acme/repo#42"), ("acme/repo", 42))
        with self.assertRaises(ValueError):
            bot.parse_pr_ref("bad-ref")

    def test_state_file_permissions(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / "state.json"
            bot.save_state(p, {"demo/app#1": "abc"})
            self.assertEqual(p.stat().st_mode & 0o777, 0o600)
            self.assertEqual(json.loads(p.read_text(encoding="utf-8"))["reviewed"], {"demo/app#1": "abc"})


if __name__ == "__main__":
    unittest.main()
