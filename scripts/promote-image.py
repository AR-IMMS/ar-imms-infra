"""Validate a release event and update exactly one production image anchor."""

import os
import re
from pathlib import Path

SERVICES = {
    "core-backend": {
        "anchor": "core-image",
        "repository": "ghcr.io/ar-imms/core-backend",
    },
    "fleet-manager": {
        "anchor": "fleet-image",
        "repository": "ghcr.io/ar-imms/fleet-manager",
    },
    "telemetry-sink": {
        "anchor": "telemetry-sink-image",
        "repository": "ghcr.io/ar-imms/telemetry-sink",
    },
    "sre-agent": {
        "anchor": "sre-agent-image",
        "repository": "ghcr.io/ar-imms/sre-agent",
    },
}


def replace_pin(content: str, service: str, digest: str) -> str:
    if service not in SERVICES:
        raise ValueError("Unsupported service")
    if not re.fullmatch(r"sha256:[a-f0-9]{64}", digest):
        raise ValueError("Invalid image digest")

    config = SERVICES[service]
    anchor = config["anchor"]
    repository = config["repository"]
    prefix = f"x-{anchor}: &{anchor} {repository}@"
    pattern = rf"(?m)^{re.escape(prefix)}sha256:[a-f0-9]{{64}}$"
    # Fail closed if the key is missing, duplicated, or not canonical.
    keys = re.findall(rf"(?m)^x-{re.escape(anchor)}[ \t]*:", content)
    if len(keys) != 1 or len(re.findall(pattern, content)) != 1:
        raise ValueError(f"Expected exactly one canonical {anchor} anchor")
    return re.sub(pattern, prefix + digest, content)


def main() -> None:
    service = os.environ.get("SERVICE", "")
    if service not in SERVICES:
        raise ValueError("Unsupported service")
    if os.environ.get("SOURCE_REF") not in ("refs/heads/main", "refs/heads/dev"):
        raise ValueError("Production promotion requires dev or main")
    if not re.fullmatch(r"[a-f0-9]{40}", os.environ.get("SOURCE_COMMIT", "")):
        raise ValueError("Invalid source commit")

    path = Path("deploy/compose.production.yaml")
    original = path.read_text(encoding="utf-8")
    updated = replace_pin(original, service, os.environ.get("DIGEST", ""))
    if updated != original:
        path.write_text(updated, encoding="utf-8", newline="\n")

    # The workflow uses this allowlisted repository to verify GHCR.
    print(SERVICES[service]["repository"])


if __name__ == "__main__":
    main()
