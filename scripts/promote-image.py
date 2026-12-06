"""Validate a Core release event and update exactly one production image anchor."""
import os
import re
from pathlib import Path


def replace_pin(content: str, digest: str) -> str:
    if not re.fullmatch(r"sha256:[a-f0-9]{64}", digest):
        raise ValueError("Invalid image digest")
    pattern = r"(?m)^x-core-image: &core-image ghcr\.io/ar-imms/core-backend@sha256:[a-f0-9]{64}$"
    if len(re.findall(pattern, content)) != 1:
        raise ValueError("Expected exactly one canonical Core image anchor")
    return re.sub(pattern, f"x-core-image: &core-image ghcr.io/ar-imms/core-backend@{digest}", content)


def main() -> None:
    if os.environ.get("SERVICE") != "core-backend":
        raise ValueError("Unsupported service")
    if os.environ.get("SOURCE_REF") not in (
        "refs/heads/main",
        "refs/heads/dev",
    ):
        raise ValueError("Production requires main")
    if not re.fullmatch(r"[a-f0-9]{40}", os.environ.get("SOURCE_COMMIT", "")):
        raise ValueError("Invalid source commit")
    path = Path("deploy/compose.production.yaml")
    original = path.read_text(encoding="utf-8")
    updated = replace_pin(original, os.environ["DIGEST"])
    if updated != original:
        path.write_text(updated, encoding="utf-8")


if __name__ == "__main__":
    main()
