"""Unit tests for R2 telemetry compaction runner script; no external dependencies required."""

import importlib.util
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/run-r2-compaction.py"
SPEC = importlib.util.spec_from_file_location("run_r2_compaction", SCRIPT)
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)


class RunR2CompactionTests(unittest.TestCase):
    def test_extract_r2_env_valid_and_optional_prefix(self):
        r2_env = MODULE.extract_r2_env(
            {
                "sops": {"version": "3.13.3"},
                "CORE_MONGODB_URI": "mongodb://ignored",
                "TELEMETRY_R2_ENDPOINT": " https://example.r2.cloudflarestorage.com ",
                "TELEMETRY_R2_BUCKET": "ar-imms",
                "TELEMETRY_R2_ACCESS_KEY_ID": "key-123",
                "TELEMETRY_R2_SECRET_ACCESS_KEY": "secret-456",
                "TELEMETRY_R2_PREFIX": None,
            }
        )
        self.assertEqual(
            r2_env,
            {
                "TELEMETRY_R2_ENDPOINT": "https://example.r2.cloudflarestorage.com",
                "TELEMETRY_R2_BUCKET": "ar-imms",
                "TELEMETRY_R2_ACCESS_KEY_ID": "key-123",
                "TELEMETRY_R2_SECRET_ACCESS_KEY": "secret-456",
                "TELEMETRY_R2_PREFIX": "",
            },
        )

    def test_extract_r2_env_rejects_missing_or_invalid_without_leaking_values(self):
        with self.assertRaises(ValueError):
            MODULE.extract_r2_env(["not", "a", "dict"])

        secret_sentinel = "SUPER_SECRET_SHOULD_NOT_APPEAR"
        for bad in (
            {
                "TELEMETRY_R2_ENDPOINT": "https://example.r2.cloudflarestorage.com",
                "TELEMETRY_R2_BUCKET": "ar-imms",
                "TELEMETRY_R2_ACCESS_KEY_ID": "key-123",
            },
            {
                "TELEMETRY_R2_ENDPOINT": "https://example.r2.cloudflarestorage.com",
                "TELEMETRY_R2_BUCKET": "ar-imms",
                "TELEMETRY_R2_ACCESS_KEY_ID": "key-123",
                "TELEMETRY_R2_SECRET_ACCESS_KEY": "   ",
            },
            {
                "TELEMETRY_R2_ENDPOINT": "https://example.r2.cloudflarestorage.com",
                "TELEMETRY_R2_BUCKET": "ar-imms",
                "TELEMETRY_R2_ACCESS_KEY_ID": "key-123",
                "TELEMETRY_R2_SECRET_ACCESS_KEY": {"nested": secret_sentinel},
            },
            {
                "TELEMETRY_R2_ENDPOINT": "https://example.r2.cloudflarestorage.com",
                "TELEMETRY_R2_BUCKET": "ar-imms",
                "TELEMETRY_R2_ACCESS_KEY_ID": "key-123",
                "TELEMETRY_R2_SECRET_ACCESS_KEY": True,
            },
        ):
            with self.assertRaises(ValueError) as ctx:
                MODULE.extract_r2_env(bad)
            self.assertNotIn(secret_sentinel, str(ctx.exception))

    def test_build_compaction_cmd_valid_options_and_flags(self):
        cmd = MODULE.build_compaction_cmd(
            signals="logs, metrics, logs",
            dates="2026-12-26, 2026-12-27",
            min_files="3",
            allow_today=True,
            dry_run=True,
        )
        self.assertEqual(
            cmd,
            [
                "uv",
                "run",
                "--quiet",
                "--no-sync",
                "python",
                "-m",
                "storage.compaction",
                "--mode",
                "r2",
                "--json",
                "--signals",
                "logs,metrics",
                "--min-files",
                "3",
                "--date",
                "2026-12-26",
                "--date",
                "2026-12-27",
                "--allow-today",
                "--dry-run",
            ],
        )

    def test_build_compaction_cmd_rejects_bad_date_signal_min_files(self):
        for kwargs in (
            {"signals": "", "dates": "", "min_files": "2", "allow_today": False, "dry_run": False},
            {"signals": "traces", "dates": "", "min_files": "2", "allow_today": False, "dry_run": False},
            {"signals": "metrics", "dates": "2026-13-01", "min_files": "2", "allow_today": False, "dry_run": False},
            {"signals": "metrics", "dates": "2026/12/27", "min_files": "2", "allow_today": False, "dry_run": False},
            {"signals": "metrics", "dates": "", "min_files": "0", "allow_today": False, "dry_run": False},
            {"signals": "metrics", "dates": "", "min_files": "abc", "allow_today": False, "dry_run": False},
        ):
            with self.assertRaises(ValueError):
                MODULE.build_compaction_cmd(**kwargs)

    def test_build_subprocess_env_strips_sops_and_ci_secrets(self):
        base = {
            "PATH": "/usr/bin",
            "SOPS_AGE_KEY": "age-secret",
            "COOLIFY_TOKEN": "coolify-secret",
            "TS_OAUTH_CLIENT_ID": "ts-id",
            "TS_OAUTH_SECRET": "ts-secret",
            "GH_TOKEN": "gh-secret",
            "GITHUB_TOKEN": "github-secret",
            "PROMOTION_APP_PRIVATE_KEY": "pem-secret",
        }
        r2_env = {
            "TELEMETRY_R2_ENDPOINT": "https://r2.example",
            "TELEMETRY_R2_BUCKET": "ar-imms",
            "TELEMETRY_R2_ACCESS_KEY_ID": "key",
            "TELEMETRY_R2_SECRET_ACCESS_KEY": "secret",
            "TELEMETRY_R2_PREFIX": "",
        }
        child = MODULE.build_subprocess_env(base, r2_env)
        for stripped in (
            "SOPS_AGE_KEY",
            "COOLIFY_TOKEN",
            "TS_OAUTH_CLIENT_ID",
            "TS_OAUTH_SECRET",
            "GH_TOKEN",
            "GITHUB_TOKEN",
            "PROMOTION_APP_PRIVATE_KEY",
        ):
            self.assertNotIn(stripped, child)
        self.assertEqual(child["PATH"], "/usr/bin")
        self.assertEqual(child["TELEMETRY_R2_BUCKET"], "ar-imms")

    def test_render_summary_compacted_skipped_and_empty(self):
        empty_stdout, empty_md = MODULE.render_summary([], dry_run=False)
        self.assertEqual(empty_stdout, "No closed telemetry partitions found.")
        self.assertIn("No closed telemetry partitions found.", empty_md)

        results = [
            {
                "signal": "metrics",
                "dt": "2026-12-27",
                "input_files": ["a.parquet", "b.parquet"],
                "input_bytes": 4 * 1024 * 1024,
                "input_rows": 12000,
                "output_file": "telemetry/v1/metrics/dt=2026-12-27/compacted-123.parquet",
                "output_bytes": 2 * 1024 * 1024,
                "deleted_inputs": 2,
                "skipped": False,
                "skip_reason": None,
                "elapsed_seconds": 1.25,
                "saved_bytes": 2 * 1024 * 1024,
                "saved_pct": 50.0,
            },
            {
                "signal": "logs",
                "dt": "2026-12-26",
                "input_files": ["compacted-999.parquet"],
                "input_bytes": 1024 * 1024,
                "input_rows": 0,
                "output_file": None,
                "output_bytes": 0,
                "deleted_inputs": 0,
                "skipped": True,
                "skip_reason": "already_compacted",
                "elapsed_seconds": 0.05,
                "saved_bytes": 0,
                "saved_pct": 0.0,
            },
        ]
        stdout_text, md_text = MODULE.render_summary(results, dry_run=False)
        self.assertIn("[OK] metrics/dt=2026-12-27 files=2->1 rows=12000", stdout_text)
        self.assertIn("[SKIP:already_compacted] logs/dt=2026-12-26 files=1", stdout_text)
        self.assertIn("## R2 Telemetry Compaction Summary", md_text)
        self.assertIn("`metrics` | `2026-12-27` | `compacted` | 2->1 | 12000", md_text)
        self.assertIn("- **Compacted partitions:** 1", md_text)
        self.assertIn("- **Skipped partitions:** 1", md_text)
        self.assertIn("- **Deleted part files:** 2", md_text)
        self.assertIn("- **Net saved MB:** 2.00 MB", md_text)

    def test_parse_compaction_json_ignores_duckdb_progress_bar(self):
        noisy_stdout = (
            "  0% |                                        | (~16.5 minutes remaining)\r"
            " 50% |####################                    | (~0.2 minutes remaining)\n"
            + json.dumps([{"signal": "metrics", "dt": "2026-12-27", "skipped": True}], indent=2)
            + "\n"
        )
        parsed = MODULE.parse_compaction_json(noisy_stdout)
        self.assertEqual(len(parsed), 1)
        self.assertEqual(parsed[0]["dt"], "2026-12-27")

    def test_main_end_to_end_with_mocked_subprocess_and_step_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            dp_dir = tmp_path / "data-platform"
            dp_dir.mkdir()
            summary_file = tmp_path / "step_summary.md"

            sops_payload = json.dumps(
                {
                    "TELEMETRY_R2_ENDPOINT": "https://acct.r2.cloudflarestorage.com",
                    "TELEMETRY_R2_BUCKET": "ar-imms",
                    "TELEMETRY_R2_ACCESS_KEY_ID": "r2-access-key",
                    "TELEMETRY_R2_SECRET_ACCESS_KEY": "r2-secret-key",
                    "TELEMETRY_R2_PREFIX": "prod",
                }
            )
            fake_results = [
                {
                    "signal": "metrics",
                    "dt": "2026-12-27",
                    "input_files": ["p1.parquet", "p2.parquet"],
                    "input_bytes": 2097152,
                    "input_rows": 500,
                    "output_file": "telemetry/v1/metrics/dt=2026-12-27/compacted-1.parquet",
                    "output_bytes": 1048576,
                    "deleted_inputs": 2,
                    "skipped": False,
                    "skip_reason": None,
                    "elapsed_seconds": 0.42,
                    "saved_bytes": 1048576,
                    "saved_pct": 50.0,
                }
            ]
            captured: dict[str, object] = {}

            def fake_run(cmd, cwd, env, capture_output, text, check):
                captured["cmd"] = cmd
                captured["cwd"] = cwd
                captured["env"] = env
                return subprocess.CompletedProcess(
                    args=cmd,
                    returncode=0,
                    stdout=json.dumps(fake_results),
                    stderr="",
                )

            stdout_buf = io.StringIO()
            env_overrides = {
                "GITHUB_ACTIONS": "true",
                "GITHUB_STEP_SUMMARY": str(summary_file),
                "SOPS_AGE_KEY": "AGE-SECRET-KEY-123",
                "COOLIFY_TOKEN": "coolify-tok",
            }
            with (
                mock.patch.dict(MODULE.os.environ, env_overrides, clear=True),
                mock.patch.object(MODULE.sys, "stdin", io.StringIO(sops_payload)),
                mock.patch.object(MODULE.sys, "stdout", stdout_buf),
                mock.patch.object(MODULE.subprocess, "run", side_effect=fake_run),
            ):
                rc = MODULE.main(["--stdin", "--data-platform-dir", str(dp_dir)])

            self.assertEqual(rc, 0)
            stdout_val = stdout_buf.getvalue()
            self.assertIn("::add-mask::r2-access-key", stdout_val)
            self.assertIn("::add-mask::r2-secret-key", stdout_val)
            self.assertIn("::add-mask::https://acct.r2.cloudflarestorage.com", stdout_val)
            self.assertIn("[OK] metrics/dt=2026-12-27 files=2->1 rows=500", stdout_val)
            self.assertEqual(captured["cwd"], str(dp_dir))
            child_env = captured["env"]
            self.assertNotIn("SOPS_AGE_KEY", child_env)
            self.assertNotIn("COOLIFY_TOKEN", child_env)
            self.assertEqual(child_env["TELEMETRY_R2_PREFIX"], "prod")
            self.assertTrue(summary_file.exists())
            self.assertIn("## R2 Telemetry Compaction Summary", summary_file.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
