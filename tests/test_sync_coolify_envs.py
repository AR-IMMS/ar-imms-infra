"""Unit tests for Coolify environment sync script; no external dependencies required."""

import importlib.util
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
import urllib.error
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/sync-coolify-envs.py"
SPEC = importlib.util.spec_from_file_location("sync_coolify_envs", SCRIPT)
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)


class SyncCoolifyEnvsTests(unittest.TestCase):
    def test_build_payload_single_and_multiline_with_crlf(self):
        payload = MODULE.build_payload(
            {
                "sops": {"version": "3.9.4"},
                "SKIPPED_NULL": None,
                "CORE_MONGODB_URI": "mongodb+srv://u:p$1@cluster.example/db",
                "IAM_JWT_PRIVATE_KEY": "-----BEGIN PRIVATE KEY-----\r\nABC\r\n-----END PRIVATE KEY-----\r",
                "MAIL_SMTP_PORT": 587,
                "TICKET_API_ENABLED": True,
                "MAIL_SMTP_SECURE": False,
            }
        )
        self.assertEqual(
            payload["data"],
            [
                {
                    "key": "CORE_MONGODB_URI",
                    "value": "mongodb+srv://u:p$1@cluster.example/db",
                    "is_preview": False,
                    "is_multiline": False,
                    "is_literal": True,
                },
                {
                    "key": "IAM_JWT_PRIVATE_KEY",
                    "value": "-----BEGIN PRIVATE KEY-----\nABC\n-----END PRIVATE KEY-----\n",
                    "is_preview": False,
                    "is_multiline": True,
                    "is_literal": False,
                },
                {
                    "key": "MAIL_SMTP_PORT",
                    "value": "587",
                    "is_preview": False,
                    "is_multiline": False,
                    "is_literal": True,
                },
                {
                    "key": "MAIL_SMTP_SECURE",
                    "value": "false",
                    "is_preview": False,
                    "is_multiline": False,
                    "is_literal": True,
                },
                {
                    "key": "TICKET_API_ENABLED",
                    "value": "true",
                    "is_preview": False,
                    "is_multiline": False,
                    "is_literal": True,
                },
            ],
        )

    def test_build_payload_rejects_invalid_inputs(self):
        for bad in (
            [],
            "not-a-dict",
            {},
            {"sops": {"age": []}, "EMPTY": None},
            {"bad-key": "value"},
            {"123_BAD": "value"},
            {"NESTED_DICT": {"a": 1}},
            {"NESTED_LIST": ["a"]},
        ):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                MODULE.build_payload(bad)

    def test_build_payload_error_does_not_leak_nested_secret_value(self):
        secret_marker = "TOP_SECRET_VALUE_SHOULD_NOT_APPEAR"
        with self.assertRaises(ValueError) as ctx:
            MODULE.build_payload({"NESTED": {"token": secret_marker}})
        self.assertNotIn(secret_marker, str(ctx.exception))

    def test_validate_coolify_target(self):
        url = MODULE.validate_coolify_target("https://coolify.example.com:8000/", "abc-123")
        self.assertEqual(url, "https://coolify.example.com:8000/api/v1/applications/abc-123/envs/bulk")

        for bad_url, bad_uuid in (
            ("ftp://coolify.example.com", "abc-123"),
            ("https://coolify.example.com/subpath", "abc-123"),
            ("https://coolify.example.com", "abc/123"),
            ("https://coolify.example.com", ""),
        ):
            with self.subTest(bad_url=bad_url, bad_uuid=bad_uuid), self.assertRaises(ValueError):
                MODULE.validate_coolify_target(bad_url, bad_uuid)

    def test_dry_run_cli_never_leaks_secret_values(self):
        secret_value = "SUPER_SECRET_DO_NOT_PRINT_12345"
        pem_secret = "-----BEGIN PRIVATE KEY-----\nSECRET_PEM_BODY\n-----END PRIVATE KEY-----"
        raw_json = json.dumps(
            {
                "CORE_MONGODB_URI": secret_value,
                "IAM_JWT_PRIVATE_KEY": pem_secret,
            }
        )
        result = subprocess.run(
            [sys.executable, str(SCRIPT), "--stdin", "--dry-run"],
            input=raw_json,
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        combined = result.stdout + result.stderr
        self.assertIn("CORE_MONGODB_URI (literal)", result.stdout)
        self.assertIn("IAM_JWT_PRIVATE_KEY (multiline)", result.stdout)
        self.assertNotIn(secret_value, combined)
        self.assertNotIn("SECRET_PEM_BODY", combined)

    def test_sync_envs_sends_patch_with_bearer_and_payload(self):
        payload = MODULE.build_payload({"TAILSCALE_BIND_ADDRESS": "100.64.0.10"})
        captured = {}

        class FakeResponse:
            status = 200

            def __enter__(self):
                return self

            def __exit__(self, exc_type, exc, tb):
                return False

        def fake_urlopen(req, timeout=0):
            captured["url"] = req.full_url
            captured["method"] = req.get_method()
            captured["headers"] = {k.lower(): v for k, v in req.header_items()}
            captured["body"] = json.loads(req.data.decode("utf-8"))
            captured["timeout"] = timeout
            return FakeResponse()

        with mock.patch.object(MODULE.urllib.request, "urlopen", side_effect=fake_urlopen):
            MODULE.sync_envs("https://coolify.local:8000", "res-1", "tok-abc", payload, timeout=15)

        self.assertEqual(captured["url"], "https://coolify.local:8000/api/v1/applications/res-1/envs/bulk")
        self.assertEqual(captured["method"], "PATCH")
        self.assertEqual(captured["headers"]["authorization"], "Bearer tok-abc")
        self.assertEqual(captured["headers"]["content-type"], "application/json")
        self.assertEqual(captured["headers"]["accept"], "application/json")
        self.assertEqual(captured["body"], payload)
        self.assertEqual(captured["timeout"], 15)

    def test_sync_envs_http_error_does_not_leak_body(self):
        payload = MODULE.build_payload({"CORE_MONGODB_URI": "secret-uri-value"})
        err = urllib.error.HTTPError(
            "https://coolify.local/api/v1/applications/res-1/envs/bulk",
            422,
            "Unprocessable Entity",
            hdrs=None,
            fp=io.BytesIO(b'{"message":"secret-uri-value"}'),
        )
        with mock.patch.object(MODULE.urllib.request, "urlopen", side_effect=err):
            with self.assertRaises(RuntimeError) as ctx:
                MODULE.sync_envs("https://coolify.local", "res-1", "tok-abc", payload)
        self.assertIn("422", str(ctx.exception))
        self.assertNotIn("secret-uri-value", str(ctx.exception))

    def test_input_file_cli_live_mode_missing_token_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "env.json"
            path.write_text('{"TAILSCALE_BIND_ADDRESS": "100.64.0.10"}', encoding="utf-8")
            env = {k: v for k, v in os.environ.items() if k not in {"COOLIFY_URL", "COOLIFY_RESOURCE_UUID", "COOLIFY_TOKEN"}}
            env["COOLIFY_URL"] = "https://coolify.local"
            env["COOLIFY_RESOURCE_UUID"] = "res-1"
            result = subprocess.run(
                [sys.executable, str(SCRIPT), "--input", str(path)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("COOLIFY_TOKEN", result.stderr)


if __name__ == "__main__":
    unittest.main()
