#!/usr/bin/env python3
"""Run daily Cloudflare R2 Parquet compaction using SOPS-decrypted production env vars."""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from collections.abc import Mapping, Sequence
from datetime import date
from pathlib import Path
from typing import Any, TextIO

REQUIRED_R2_KEYS = (
    "TELEMETRY_R2_ENDPOINT",
    "TELEMETRY_R2_BUCKET",
    "TELEMETRY_R2_ACCESS_KEY_ID",
    "TELEMETRY_R2_SECRET_ACCESS_KEY",
)
OPTIONAL_R2_KEYS = ("TELEMETRY_R2_PREFIX",)
MASKED_R2_KEYS = (
    "TELEMETRY_R2_ACCESS_KEY_ID",
    "TELEMETRY_R2_SECRET_ACCESS_KEY",
    "TELEMETRY_R2_ENDPOINT",
)
STRIPPED_ENV_KEYS = (
    "SOPS_AGE_KEY",
    "COOLIFY_TOKEN",
    "TS_OAUTH_CLIENT_ID",
    "TS_OAUTH_SECRET",
    "GH_TOKEN",
    "GITHUB_TOKEN",
    "PROMOTION_APP_PRIVATE_KEY",
)
VALID_SIGNALS = ("metrics", "logs")
DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")


def _normalize_r2_scalar(key: str, value: Any) -> str:
    """Validate and normalize a scalar R2 config value without exposing secrets in errors."""
    if isinstance(value, (dict, list, bool)):
        raise ValueError(
            f"R2 configuration key {key!r} must be a scalar string/number, not {type(value).__name__}"
        )
    if isinstance(value, (int, float)):
        return str(value).strip()
    if isinstance(value, str):
        return value.strip()
    raise ValueError(f"Unsupported value type for R2 configuration key {key!r}: {type(value).__name__}")


def extract_r2_env(raw_mapping: Any) -> dict[str, str]:
    """Extract only the TELEMETRY_R2_* variables from a decrypted SOPS JSON mapping."""
    if not isinstance(raw_mapping, dict):
        raise ValueError("Input JSON root must be an object mapping variable names to values")

    extracted: dict[str, str] = {}
    for key in REQUIRED_R2_KEYS:
        if key not in raw_mapping or raw_mapping[key] is None:
            raise ValueError(f"Missing required R2 configuration key: {key}")
        normalized = _normalize_r2_scalar(key, raw_mapping[key])
        if not normalized:
            raise ValueError(f"Required R2 configuration key must not be blank: {key}")
        extracted[key] = normalized

    for key in OPTIONAL_R2_KEYS:
        value = raw_mapping.get(key)
        if value is None:
            extracted[key] = ""
        else:
            extracted[key] = _normalize_r2_scalar(key, value)

    return extracted


def build_compaction_cmd(
    *,
    signals: str,
    dates: str,
    min_files: str,
    allow_today: bool,
    dry_run: bool,
) -> list[str]:
    """Validate compaction parameters and construct the uv/python CLI command."""
    raw_signals = [token.strip() for token in signals.split(",") if token.strip()]
    if not raw_signals:
        raise ValueError("signals must include at least one of: metrics, logs")

    normalized_signals_list: list[str] = []
    seen_signals: set[str] = set()
    for sig in raw_signals:
        if sig not in VALID_SIGNALS:
            raise ValueError(f"Unsupported signal {sig!r}; expected subset of {VALID_SIGNALS}")
        if sig not in seen_signals:
            seen_signals.add(sig)
            normalized_signals_list.append(sig)
    normalized_signals = ",".join(normalized_signals_list)

    try:
        min_files_int = int(str(min_files).strip())
    except ValueError as exc:
        raise ValueError(f"Invalid min_files {min_files!r}; expected integer >= 1") from exc
    if min_files_int < 1:
        raise ValueError(f"min_files must be >= 1, got {min_files_int}")

    parsed_dates: list[str] = []
    if dates.strip():
        for raw_date in dates.split(","):
            token = raw_date.strip()
            if not token:
                continue
            if not DATE_RE.match(token):
                raise ValueError(f"Invalid date {token!r}; expected YYYY-MM-DD")
            try:
                date.fromisoformat(token)
            except ValueError as exc:
                raise ValueError(f"Invalid calendar date {token!r}") from exc
            parsed_dates.append(token)

    cmd = [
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
        normalized_signals,
        "--min-files",
        str(min_files_int),
    ]
    for d in parsed_dates:
        cmd.extend(["--date", d])
    if allow_today:
        cmd.append("--allow-today")
    if dry_run:
        cmd.append("--dry-run")
    return cmd


def build_subprocess_env(base_env: Mapping[str, str], r2_env: Mapping[str, str]) -> dict[str, str]:
    """Build a sanitized environment for storage.compaction without CI/SOPS/Coolify secrets."""
    child_env = dict(base_env)
    for key in STRIPPED_ENV_KEYS:
        child_env.pop(key, None)
    child_env.update(r2_env)
    return child_env


def mask_secrets_if_gha(
    r2_env: Mapping[str, str],
    env: Mapping[str, str],
    stream: TextIO,
) -> None:
    """Emit GitHub Actions ::add-mask:: directives for sensitive R2 values."""
    if env.get("GITHUB_ACTIONS") != "true":
        return
    for key in MASKED_R2_KEYS:
        val = r2_env.get(key, "")
        if val:
            stream.write(f"::add-mask::{val}\n")
    stream.flush()


def _mb(num_bytes: Any) -> str:
    return f"{float(num_bytes or 0) / (1024 * 1024):.2f} MB"


def render_summary(results: list[dict[str, Any]], *, dry_run: bool) -> tuple[str, str]:
    """Render human-readable stdout text and a Markdown summary for GITHUB_STEP_SUMMARY."""
    mode_label = "dry-run" if dry_run else "live"
    if not results:
        msg = "No closed telemetry partitions found."
        md = (
            "## R2 Telemetry Compaction Summary\n\n"
            f"- **Mode:** `{mode_label}`\n"
            f"- **Result:** {msg}\n"
        )
        return msg, md

    stdout_lines: list[str] = []
    md_lines: list[str] = [
        "## R2 Telemetry Compaction Summary",
        "",
        f"- **Mode:** `{mode_label}`",
        "",
        "| Signal | Date (UTC) | Status | Files | Rows | Size | Saved | Time |",
        "| :--- | :--- | :--- | ---: | ---: | :--- | :--- | ---: |",
    ]

    compacted_count = 0
    skipped_count = 0
    deleted_total = 0
    saved_bytes_total = 0

    for item in results:
        signal = str(item.get("signal", ""))
        dt = str(item.get("dt", ""))
        input_files = item.get("input_files") or []
        file_count = len(input_files)
        input_bytes = int(item.get("input_bytes") or 0)
        output_bytes = int(item.get("output_bytes") or 0)
        input_rows = int(item.get("input_rows") or 0)
        saved_bytes = int(item.get("saved_bytes") or 0)
        saved_pct = float(item.get("saved_pct") or 0.0)
        deleted_inputs = int(item.get("deleted_inputs") or 0)
        elapsed = float(item.get("elapsed_seconds") or 0.0)
        skipped = bool(item.get("skipped"))
        skip_reason = item.get("skip_reason") or "skipped"

        if skipped:
            skipped_count += 1
            stdout_lines.append(
                f"[SKIP:{skip_reason}] {signal}/dt={dt} files={file_count} size={_mb(input_bytes)}"
            )
            md_lines.append(
                f"| `{signal}` | `{dt}` | `skip:{skip_reason}` | {file_count} | - | {_mb(input_bytes)} | - | {elapsed:.2f}s |"
            )
        else:
            compacted_count += 1
            deleted_total += deleted_inputs
            saved_bytes_total += saved_bytes
            stdout_lines.append(
                f"[OK] {signal}/dt={dt} files={file_count}->1 rows={input_rows} "
                f"size={_mb(input_bytes)}->{_mb(output_bytes)} saved={saved_pct:.1f}% "
                f"deleted={deleted_inputs} time={elapsed:.2f}s out={item.get('output_file')}"
            )
            md_lines.append(
                f"| `{signal}` | `{dt}` | `compacted` | {file_count}->1 | {input_rows} | "
                f"{_mb(input_bytes)} -> {_mb(output_bytes)} | {_mb(saved_bytes)} ({saved_pct:.1f}%) | {elapsed:.2f}s |"
            )

    md_lines.extend(
        [
            "",
            f"- **Compacted partitions:** {compacted_count}",
            f"- **Skipped partitions:** {skipped_count}",
            f"- **Deleted part files:** {deleted_total}",
            f"- **Net saved MB:** {_mb(saved_bytes_total)}",
            "",
        ]
    )
    return "\n".join(stdout_lines), "\n".join(md_lines)


def parse_compaction_json(stdout: str) -> list[dict[str, Any]]:
    """Parse the JSON list emitted by storage.compaction, ignoring any DuckDB progress-bar stdout."""
    text = stdout.strip()
    if not text:
        raise ValueError("Empty stdout from storage.compaction")
    try:
        parsed = json.loads(text)
        if isinstance(parsed, list):
            return parsed
    except json.JSONDecodeError:
        pass

    decoder = json.JSONDecoder()
    search_from = 0
    while True:
        idx = text.find("[", search_from)
        if idx == -1:
            break
        try:
            parsed, end_idx = decoder.raw_decode(text, idx)
        except json.JSONDecodeError:
            search_from = idx + 1
            continue
        if isinstance(parsed, list) and not text[end_idx:].strip():
            return parsed
        search_from = idx + 1

    raise ValueError("Expected JSON list output from storage.compaction")


def _parse_bool_env(raw: str | None) -> bool:
    return (raw or "").strip().lower() == "true"


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Run R2 Parquet compaction with SOPS-decrypted env vars")
    parser.add_argument("--stdin", action="store_true", help="Read SOPS-decrypted JSON from stdin")
    parser.add_argument("--data-platform-dir", required=True, help="Path to ar-imms-data-platform checkout")
    parser.add_argument("--signals", default=os.environ.get("COMPACT_SIGNALS", "metrics,logs"))
    parser.add_argument("--dates", default=os.environ.get("COMPACT_DATES", ""))
    parser.add_argument("--min-files", default=os.environ.get("COMPACT_MIN_FILES", "2"))
    parser.add_argument(
        "--allow-today",
        action="store_true",
        default=_parse_bool_env(os.environ.get("COMPACT_ALLOW_TODAY")),
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        default=_parse_bool_env(os.environ.get("COMPACT_DRY_RUN")),
    )
    args = parser.parse_args(argv)

    if not args.stdin:
        print("error: --stdin is required", file=sys.stderr)
        return 2

    data_platform_dir = Path(args.data_platform_dir)
    if not data_platform_dir.is_dir():
        print(f"error: data-platform directory does not exist: {data_platform_dir}", file=sys.stderr)
        return 2

    try:
        raw_mapping = json.load(sys.stdin)
        r2_env = extract_r2_env(raw_mapping)
        cmd = build_compaction_cmd(
            signals=args.signals,
            dates=args.dates,
            min_files=args.min_files,
            allow_today=args.allow_today,
            dry_run=args.dry_run,
        )
    except (json.JSONDecodeError, ValueError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2

    mask_secrets_if_gha(r2_env, os.environ, sys.stdout)
    child_env = build_subprocess_env(os.environ, r2_env)

    proc = subprocess.run(
        cmd,
        cwd=str(data_platform_dir),
        env=child_env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        if proc.stderr.strip():
            print(proc.stderr.strip(), file=sys.stderr)
        if proc.stdout.strip():
            print(proc.stdout.strip(), file=sys.stderr)
        return proc.returncode

    try:
        results = parse_compaction_json(proc.stdout)
    except ValueError as exc:
        print(f"error: failed to parse compaction JSON output: {exc}", file=sys.stderr)
        if proc.stdout.strip():
            print(proc.stdout.strip(), file=sys.stderr)
        return 1

    stdout_text, md_summary = render_summary(results, dry_run=args.dry_run)
    print(stdout_text)

    summary_path = os.environ.get("GITHUB_STEP_SUMMARY", "").strip()
    if summary_path:
        with open(summary_path, "a", encoding="utf-8") as fh:
            fh.write(md_summary)
            if not md_summary.endswith("\n"):
                fh.write("\n")

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
