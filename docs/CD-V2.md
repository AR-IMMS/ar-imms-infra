# Automated image promotion (CD v2)

Core `main` push runs Release, reuses CI, publishes the tested image and sends a repository_dispatch event. Manual releases from `dev` publish only. Infra verifies the SHA tag/digest pair in GHCR and opens a promotion PR. Human merge to Infra `main` triggers existing CD via Tailscale and Coolify. Manual CD remains available. No automatic PR merge or rollback.

## Setup once (Infra first)

1. Create an organization-owned GitHub App (no webhook needed), install it on **ar-imms-infra only**, with repository Contents read/write and Pull requests read/write. Metadata read is implicit. Do not grant administration or workflows permissions or branch protection bypass.
2. Set repository Actions variable `PROMOTION_APP_ID` and secret `PROMOTION_APP_PRIVATE_KEY` in both Infra and Core (or organization equivalents restricted to both repositories). The key is the App private PEM; never commit it. Restrict trusted workflow writers. This shared App credential can write to Infra; keep it out of untrusted workflows.
3. If Core GHCR package is private, grant `ar-imms-infra` Read under package settings > Manage Actions access. The Infra GITHUB_TOKEN uses packages:read to verify the manifest. Existing VPS pull access is unchanged.
4. Merge Infra patch first. Keep Coolify Auto Deploy disabled and existing production environment/Tailscale configuration unchanged. Protect Infra main and require human review; do not grant the App bypass. Then apply Core patch on dev (where release.yml exists), review and merge to main. This first main push can publish and open a promotion PR.
5. If the organization disallows the App or its secret, promotion fails closed; manually update the pinned digest and use existing CD as fallback.

## Daily use

Merge Core code to main, watch Release and Infra Promote published image. Review the generated promotion PR (image, source commit, migration and durable workflow compatibility); close older pending promotion PRs and ensure the selected release is still desired before merge. Merging a change to deploy/compose.production.yaml triggers production deployment automatically. Watch Deploy production; verify runtime digest and IAM/other business smoke tests. Avoid changing Infra main while deployment runs, as Coolify follows main. For a failed/stale deploy inspect Coolify, then manually dispatch current main if safe.

## Limits

Only Core is supported. Events are authenticated by GitHub repository write permission; payload checks and GHCR tag/digest verification do not prove source branch provenance independently. Review the source run and commit before merge. Older release events may arrive late; no automatic ordering or superseding. Replays of the current digest are no-ops; existing open PRs are reused. The existing stack may recreate multiple services. No migration rollback, image attestation, or zero-downtime guarantee is added. See CD-PRODUCTION.md for operational prerequisites and rollback; reverting the pin now triggers CD on merge, so do not dispatch it again unless needed.
