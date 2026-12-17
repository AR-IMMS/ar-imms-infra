#!/usr/bin/env python3
"""Sync a flat JSON env-var map (e.g. from `sops -d --output-type json`) to Coolify."""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.request
from typing import Any

ENV_KEY_RE = re.compile(r"^[A-Z][A-Z0-9_]*$")
COOLIFY_URL_RE = re.compile(r"^https?://[^/]+$")
RESOURCE_UUID_RE = re.compile(r"^[a-zA-Z0-9-]+$")


def _normalize_scalar(key: str, value: Any) -> str:
    """Convert scalar JSON values into normalized string values without exposing values in errors."""
    if isinstance(value, (dict, list)):
        raise ValueError(f"Environment variable {key!r} must have a scalar value, not {type(value).__name__}")
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (int, float)):
        return str(value)
    if isinstance(value, str):
        return value.replace("\r\n", "\n").replace("\r", "\n")
    raise ValueError(f"Unsupported value type for environment variable {key!r}: {type(value).__name__}")


def build_payload(raw_mapping: Any) -> dict[str, list[dict[str, Any]]]:
    """Build Coolify PATCH /api/v1/applications/{uuid}/envs/bulk payload from a flat mapping."""
    if not isinstance(raw_mapping, dict):
        raise ValueError("Input JSON root must be an object mapping variable names to values")

    items: list[dict[str, Any]] = []
    for key in sorted(raw_mapping.keys()):
        if key == "sops":
            continue
        value = raw_mapping[key]
        if value is None:
            continue
        if not isinstance(key, str) or not ENV_KEY_RE.match(key):
            raise ValueError(f"Invalid environment variable name: {key!r}")

        str_value = _normalize_scalar(key, value)
        is_multiline = "\n" in str_value
        items.append(
            {
                "key": key,
                "value": str_value,
                "is_preview": False,
                "is_multiline": is_multiline,
                "is_literal": not is_multiline,
            }
        )

    if not items:
        raise ValueError("No environment variables found in input")

    return {"data": items}


def validate_coolify_target(coolify_url: str, resource_uuid: str) -> str:
    """Validate Coolify base URL and resource UUID and return the bulk env endpoint URL."""
    base = coolify_url.strip().rstrip("/")
    if not COOLIFY_URL_RE.match(base):
        raise ValueError("Invalid COOLIFY_URL; expected http(s)://host[:port]")
    uuid = resource_uuid.strip()
    if not RESOURCE_UUID_RE.match(uuid):
        raise ValueError("Invalid COOLIFY_RESOURCE_UUID")
    return f"{base}/api/v1/applications/{uuid}/envs/bulk"


def sync_envs(
    coolify_url: str,
    resource_uuid: str,
    token: str,
    payload: dict[str, list[dict[str, Any]]],
    timeout: int = 30,
) -> None:
    """Send bulk env-var PATCH request to Coolify without leaking secret values on error."""
    clean_token = token.strip()
    if not clean_token:
        raise ValueError("Missing COOLIFY_TOKEN")

    endpoint = validate_coolify_target(coolify_url, resource_uuid)
    body = json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(
        endpoint,
        data=body,
        method="PATCH",
        headers={
            "Authorization": f"Bearer {clean_token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            status = response.status if hasattr(response, "status") else response.getcode()
            if status < 200 or status >= 300:
                raise RuntimeError(f"Coolify API returned unexpected HTTP status {status}")
    except urllib.error.HTTPError as exc:
        raise RuntimeError(f"Coolify API request failed with HTTP status {exc.code}") from None
    except urllib.error.URLError as exc:
        raise RuntimeError(f"Failed to reach Coolify API: {exc.reason}") from None


def _read_input_json(args: argparse.Namespace) -> Any:
    if args.stdin:
        raw_text = sys.stdin.read()
    else:
        with open(args.input, encoding="utf-8") as handle:
            raw_text = handle.read()
    return json.loads(raw_text)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Sync flat JSON env vars to a Coolify resource.")
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--stdin", action="store_true", help="Read JSON mapping from standard input")
    source.add_argument("--input", help="Path to JSON mapping file")
    parser.add_argument("--dry-run", action="store_true", help="Print key names and flags without calling Coolify")
    args = parser.parse_args(argv)

    try:
        raw_mapping = _read_input_json(args)
        payload = build_payload(raw_mapping)
    except (OSError, json.JSONDecodeError, ValueError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1

    entries = payload["data"]
    if args.dry_run:
        print(f"Dry run: prepared {len(entries)} environment variables:")
        for entry in entries:
            mode = "multiline" if entry["is_multiline"] else "literal"
            print(f"  - {entry['key']} ({mode})")
        return 0

    coolify_url = os.environ.get("COOLIFY_URL", "")
    resource_uuid = os.environ.get("COOLIFY_RESOURCE_UUID", "")
    token = os.environ.get("COOLIFY_TOKEN", "")
    try:
        sync_envs(coolify_url, resource_uuid, token, payload)
    except (ValueError, RuntimeError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1

    print(f"Synced {len(entries)} environment variables to Coolify.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
