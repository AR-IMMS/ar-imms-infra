"""Unit tests for the promotion script; no external dependencies required."""

import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/promote-image.py"
SPEC = importlib.util.spec_from_file_location("promote_image", SCRIPT)
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)

CORE = "sha256:" + "a" * 64
FLEET = "sha256:" + "b" * 64
SRE_AGENT = "sha256:" + "e" * 64
NEW = "sha256:" + "c" * 64
COMPOSE = (
    f"x-core-image: &core-image ghcr.io/ar-imms/core-backend@{CORE}\n"
    "x-core-env: &core-env\n  NODE_ENV: production\n"
    f"x-fleet-image: &fleet-image ghcr.io/ar-imms/fleet-manager@{FLEET}\n"
    f"x-sre-agent-image: &sre-agent-image ghcr.io/ar-imms/sre-agent@{SRE_AGENT}\n"
    "services:\n  core-backend:\n    image: *core-image\n"
    "  core-init:\n    image: *core-image\n"
    "  fleet-manager:\n    image: *fleet-image\n"
    "  sre-agent:\n    image: *sre-agent-image\n"
)


class PromotionTests(unittest.TestCase):
    def test_core_only(self):
        self.assertEqual(MODULE.replace_pin(COMPOSE, "core-backend", NEW), COMPOSE.replace(CORE, NEW))

    def test_fleet_only(self):
        self.assertEqual(MODULE.replace_pin(COMPOSE, "fleet-manager", NEW), COMPOSE.replace(FLEET, NEW))

    def test_sre_agent_only(self):
        self.assertEqual(MODULE.replace_pin(COMPOSE, "sre-agent", NEW), COMPOSE.replace(SRE_AGENT, NEW))

    def test_noop(self):
        self.assertEqual(MODULE.replace_pin(COMPOSE, "core-backend", CORE), COMPOSE)

    def test_unsupported_service(self):
        with self.assertRaises(ValueError):
            MODULE.replace_pin(COMPOSE, "other", NEW)

    def test_invalid_digest(self):
        for value in ("", "latest", "sha256:abc", "sha256:" + "Z" * 64):
            with self.subTest(value=value), self.assertRaises(ValueError):
                MODULE.replace_pin(COMPOSE, "fleet-manager", value)

    def test_missing_anchor(self):
        with self.assertRaises(ValueError):
            MODULE.replace_pin(COMPOSE.replace("x-fleet-image:", "x-other:"), "fleet-manager", NEW)

    def test_duplicate_anchor(self):
        with self.assertRaises(ValueError):
            MODULE.replace_pin(COMPOSE + "x-fleet-image: invalid\n", "fleet-manager", NEW)

    def test_wrong_repository(self):
        with self.assertRaises(ValueError):
            MODULE.replace_pin(COMPOSE.replace("ghcr.io/ar-imms/fleet-manager", "ghcr.io/other/image"), "fleet-manager", NEW)

    def test_real_compose(self):
        original = (ROOT / "deploy/compose.production.yaml").read_text(encoding="utf-8")
        for service, config in MODULE.SERVICES.items():
            with self.subTest(service=service):
                updated = MODULE.replace_pin(original, service, NEW)
                prefix = f'x-{config["anchor"]}: &{config["anchor"]} {config["repository"]}@'
                expected = [prefix + NEW if line.startswith(prefix) else line for line in original.splitlines()]
                self.assertEqual(updated.splitlines(), expected)
                self.assertEqual(sum(line.startswith(prefix) for line in original.splitlines()), 1)

    def run_event(self, **overrides):
        env = dict(os.environ, SERVICE="fleet-manager", DIGEST=NEW,
                   SOURCE_COMMIT="d" * 40, SOURCE_REF="refs/heads/dev")
        env.update(overrides)
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "deploy/compose.production.yaml"
            path.parent.mkdir()
            path.write_text(COMPOSE, encoding="utf-8")
            result = subprocess.run([sys.executable, str(SCRIPT)], cwd=tmp, env=env,
                                    capture_output=True, text=True)
            return result, path.read_text(encoding="utf-8")

    def test_cli_success(self):
        for service, digest in (("core-backend", CORE), ("fleet-manager", FLEET), ("sre-agent", SRE_AGENT)):
            for ref in ("refs/heads/main", "refs/heads/dev"):
                with self.subTest(service=service, ref=ref):
                    result, updated = self.run_event(SERVICE=service, SOURCE_REF=ref)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout.strip(), f"ghcr.io/ar-imms/{service}")
                    self.assertEqual(updated, COMPOSE.replace(digest, NEW))

    def test_cli_invalid_event_preserves_file(self):
        for overrides in ({"SERVICE": "other"}, {"SOURCE_REF": "refs/heads/feature"},
                          {"SOURCE_COMMIT": "bad"}, {"DIGEST": "latest"}):
            with self.subTest(overrides=overrides):
                result, updated = self.run_event(**overrides)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(updated, COMPOSE)


if __name__ == "__main__":
    unittest.main()
