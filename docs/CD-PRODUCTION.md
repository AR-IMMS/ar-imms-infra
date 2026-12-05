# Production CD v1

The existing `deploy/compose.production.yaml` is the source of truth. It is standalone, and the `x-core-image` anchor pins both `core-init` and `core-backend`. Change that anchor for a Core release; do not change only the runtime service. Fleet and Restate remain pinned. No local bootstrap or CA generation is performed by CD.

## One-time setup

- Use the existing Git-backed Coolify Docker Compose **Application**, repository `AR-IMMS/ar-imms-infra`, branch `main`, compose file `/deploy/compose.production.yaml` (relative to repository root), Raw deployment mode. Verify the effective configuration and existing persistent volumes, resource identity, secrets and PKI before changing anything. If the existing resource is pasted Compose or Docker Image, do not create a duplicate stack; plan migration to Git-backed deployment first. Disable automatic webhooks for this resource so this workflow is the only normal CD trigger.
- Enable Coolify API access, create a team-scoped token with read/deploy permissions. If API source allowlisting is enabled, allow the required ephemeral runner source addresses according to your policy. Do not expose the dashboard publicly.
- Create `tag:ci-deploy` in the existing Tailscale tagOwners, owned by `group:infra-admin`. Add a grant from `tag:ci-deploy` to `tag:deployment` for `tcp:8000` (or the actual private HTTPS API port). For the readiness endpoint add only its required port and destination. Do not grant SSH or wildcard access. Create a Tailscale OAuth client limited to Auth Keys Write and `tag:ci-deploy`.
- Create GitHub environment `production` in Infra; restrict deployment to `main` and protect the branch. Configure required reviewers if available. Add environment secrets `TS_OAUTH_CLIENT_ID`, `TS_OAUTH_SECRET`, `COOLIFY_TOKEN`. Add environment variables `COOLIFY_URL` (base URL without `/api/v1`, preferably private HTTPS; private HTTP over Tailscale is supported), `COOLIFY_RESOURCE_UUID` (Git-backed application UUID), `CORE_READY_URL` (reachable private Core `/health/ready`, JSON status `ok`). Keep secrets out of Git. The server must already have GHCR pull access.
- Validate the new image's migration and initial admin seed compatibility, backup MongoDB and preserve IAM/Restate/PKI secrets. Quiesce incompatible in-flight durable operations. Confirm the existing deployment can be restored before proceeding.

## Release

1. Publish Core from its own release workflow. Verify GHCR digest.
2. Change `x-core-image` in `deploy/compose.production.yaml` to the new digest, review and merge into `main`. No app CI rerun is needed for this Infra-only change.
3. Run `gh workflow run deploy-production.yml --repo AR-IMMS/ar-imms-infra --ref main`.
4. Watch the run using GitHub Actions. The script checks the deployment UUID, polls status, compares the recorded Git commit, then checks Core readiness. Confirm actual container digest, core-init success and IAM login smoke manually on first run.

Keep main unchanged during the deployment: Coolify fetches the configured branch, not an immutable commit requested by this API. The workflow checks main before triggering and verifies the deployed commit afterward, but cannot prevent an external change in the intervening window. Do not run parallel manual deployments. Coolify may recreate more than Core because the resource is a multi-service stack.

## Rollback

Inspect failed deployments and database migration state before rollback. Revert the image reference in Git, merge, and run the same workflow. Image rollback does not reverse database migrations or durable workflow registrations. No automatic rollback, PKI rotation or destructive volume operations are performed.
