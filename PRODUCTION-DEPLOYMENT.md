# Backend-first deployment (OVH / Coolify)

Use `deploy/compose.production.yaml` **alone** from the infra repository. It pins the verified Core and Fleet images, runs Restate at the existing local version, and uses Atlas rather than a Mongo container. No observability or native Agent deployment is required. Do not run the local bootstrap against this stack.

## G01.2 coordinated release gate

The gRPC configuration requires a compatible pair of G01.2 Core and Fleet
images. Update both verified image digests together before merging the Compose
change to `main`: the existing production workflow automatically deploys
changes to this file. Do not promote one incompatible image independently.
The existing digests in this configuration patch are not new release images.
Keep this change on a feature branch until the coordinated release is ready.

Core (including `core-init`) uses `FLEET_MANAGER_GRPC_TARGET=fleet-manager:18083`
and the existing Fleet CA and Core mTLS client mounts. Fleet uses
`FLEET_GRPC_LISTEN_ADDRESS=0.0.0.0:18083` with existing Fleet HTTP TLS file
settings, a separate strict gRPC client-auth policy and Core CN authorization.
The gRPC port stays on the private Compose network, with no host port or
Traefik route. Preserve HTTPS/OpAMP and Restate settings.

G01.2 changes identity semantics and native/event contracts. Before deploying,
explicitly approve a coordinated cutover for existing Atlas data, pending
operations, outbox records and Restate journal/registrations. Stop if old state
is incompatible; do not automatically reset production data or replay v1
operations with v2 handlers. A production migration/cutover is not supplied by
this configuration patch. Validate the real Core gRPC call and mTLS rejection
cases in addition to readiness checks.

## 1. Prerequisites (before deploying)

- Configure Coolify/GHCR pull access (`read:packages` for a private package); verify the two pinned images can be pulled on OVH.
- Permit the VPS egress IP in Atlas Network Access. Use separate SRV URIs and database users for Core and Fleet. URL-encode credentials in the URI. Keep the database names `ar_imms_core` and `ar_imms_fleet`.
- Provision deployment-specific three-root PKI using `pki/provision.sh --topology three --config <deployment-config> --password-file <protected-file>` (see `pki/config.example.json` and `LOCAL-DEPLOYMENT.md`). Preserve original CA keys and password securely. The Fleet server SAN must include `fleet-manager`; Core client CN must match `CORE_CLIENT_CN`. Copy only runtime certificates/keys and CA certificates to an absolute directory on the VPS, outside the Coolify checkout. Runtime file layout is the same as `deploy/compose.local.yaml`, under `/opt/ar-imms/pki`. Ensure the Core/Fleet UID 65532 can read its own mounted key, without making private keys world-readable. Do not mount CA signing keys into application containers.
- Generate a stable Restate Ed25519 signing PEM at `/opt/ar-imms/secrets/restate-signing-key.pem` (OpenSSL `genpkey -algorithm ED25519`), protect it outside the checkout, and ensure the Restate image user can read it. Never regenerate on redeploy. To obtain the public identity, start a temporary Restate container with the same image, `configs/restate/restate.toml` mounted at `/etc/restate/restate.toml`, the key at `/run/restate/signing-key.pem`, and `RESTATE_CONFIG=/etc/restate/restate.toml`; publish no ports. Read the single `publickeyv1_...` identity from its startup logs, as the local bootstrap does, then remove the temporary container and its anonymous volumes. Use that identity for `RESTATE_IDENTITY_KEYS` in both hosts. Do not use an unsigned mode or a dummy key.

### Automated production provisioning

On the OVH host, from a trusted checkout of this repository, run `bash scripts/install-tools.sh` then `sudo bash scripts/provision-production.sh`. The script uses the existing three-root issuer, keeps CA material in `/opt/ar-imms/issuer`, installs only runtime leaf pairs and trust certificates under `/opt/ar-imms/pki`, and writes a root-only `/opt/ar-imms/secrets/generated.env`. It never intentionally rotates existing keys. If a bundle is incomplete or inconsistent, restore/reconcile before retrying. Keep protected backups of issuer and secrets directories before deployment.

Import the nine generated values into Coolify (PEM values must preserve actual newlines; verify in the individual variable editor if bulk import does not support multiline). Supply the remaining five required variables separately: `CORE_MONGODB_URI`, `FLEET_MONGODB_URI`, `IAM_BROWSER_ALLOWED_ORIGINS`, `IAM_BOOTSTRAP_EMAIL`, `FLEET_OPAMP_ENDPOINT`. Do not paste generated values into chat, commit them, or include them in support logs. The generated bootstrap password is temporary and must be changed after initial login.

## 2. Coolify configuration

Create a Git-backed Docker Compose resource pointing to the infra repository and the reviewed deployment branch. Set Compose location to `/deploy/compose.production.yaml`; retain repository checkout access to `configs/restate/restate.toml`. Set a domain with HTTPS for **core-backend:8080 only**. Do not expose Fleet HTTP, OpAMP, Restate ingress or Restate Admin. Verify Coolify resolves the relative config mount and preserves the `restate-data` volume between deployments.

Supply these values using Coolify runtime environment settings (not Git). Required values must be nonempty.

| Variable | Value / purpose |
|---|---|
| `CORE_MONGODB_URI` | Core Atlas SRV URI |
| `FLEET_MONGODB_URI` | Fleet Atlas SRV URI |
| `IAM_BROWSER_ALLOWED_ORIGINS` | Exact comma-separated HTTPS frontend origins; local HTTP localhost origins are supported for development |
| `IAM_BROWSER_CSRF_SECRET` | Independent random secret, at least 32 characters |
| `IAM_JWT_PRIVATE_KEY`, `IAM_JWT_PUBLIC_KEY` | Matching RSA PEM pair; preserve PEM newlines using Coolify multiline values |
| `AGENT_ENROLLMENT_RECOVERY_KEY` | Independent random 32-byte base64 key |
| `FLEET_ENROLLMENT_ENCRYPTION_KEY` | Independent random 32-byte base64 key |
| `FLEET_ENROLLMENT_EVENT_KEY` | Random 32-byte hex key, shared by both services |
| `FLEET_OPERATION_SUBMISSION_KEY` | Different random 32-byte hex key |
| `RESTATE_IDENTITY_KEYS` | Restate public request-signing identity from step 1 |
| `CORE_CLIENT_CN` | Optional, defaults to `core-backend-local`; must match actual cert |
| `INGRESS_CLIENT_CN` | Optional, defaults to existing ingress client identity; distinct from Core |
| `FLEET_OPAMP_ENDPOINT` | Planned external `wss://.../v1/opamp` endpoint; not exposed in this phase |
| `IAM_BOOTSTRAP_EMAIL`, `IAM_BOOTSTRAP_PASSWORD` | Initial administrator email and strong password (minimum 12 characters) |
| `IAM_BOOTSTRAP_USERNAME`, `IAM_BOOTSTRAP_USER_ID` | Optional defaults from the existing Core env template |

Use `openssl rand -base64 32` or `openssl rand -hex 32` as appropriate, with independent calls. Avoid printing values in support logs. Keep signing/encryption keys across redeploys. SameSite remains the Core default (`lax`); validate browser login/refresh with the actual frontend domain, preferably same-site HTTPS. Do not enable cross-site compatibility without verification.

### 2.1 Managing Production Env Vars with SOPS + age (Recommended)

Instead of entering ~55 environment variables manually in the Coolify UI, you can store them encrypted in Git (`deploy/secrets/production.enc.yaml`) using `SOPS + age` and let `.github/workflows/deploy-production.yml` sync them to Coolify via `scripts/sync-coolify-envs.py` before deploying.

1. **One-time setup (local workstation):**
   - Install `sops` and `age` (`winget install FiloSottile.age Mozilla.sops` on Windows, or `brew install sops age` on macOS).
   - Generate an `age` keypair (back up the private key in a password manager; never commit it):
     ```bash
     age-keygen -o ~/.config/sops/age/keys.txt
     ```
     (On Windows PowerShell: `%AppData%\sops\age\keys.txt` or set `$env:SOPS_AGE_KEY_FILE`.)
   - Copy the `public key: age1...` printed by `age-keygen` into `.sops.yaml` replacing `age1REPLACE_WITH_YOUR_AGE_PUBLIC_KEY`.
2. **Create the encrypted production file:**
   On Windows PowerShell (recommended — validates placeholders, encrypts, verifies decrypt + dry-run, then deletes plaintext):
   ```powershell
   Copy-Item deploy/secrets/production.example.yaml deploy/secrets/production.yaml
   # Edit deploy/secrets/production.yaml with your real values (keep YAML flat, use | blocks for PEMs)
   .\scripts\encrypt-production-secrets.ps1
   ```
   Or manually (Linux/macOS/Windows):
   ```bash
   cp deploy/secrets/production.example.yaml deploy/secrets/production.yaml
   # Edit deploy/secrets/production.yaml with your real values (keep YAML flat, use | blocks for PEMs)
   sops encrypt --filename-override deploy/secrets/production.enc.yaml --output deploy/secrets/production.enc.yaml deploy/secrets/production.yaml
   rm deploy/secrets/production.yaml
   ```
   Verify locally without exposing values:
   ```bash
   sops -d --output-type json deploy/secrets/production.enc.yaml | python3 scripts/sync-coolify-envs.py --stdin --dry-run
   ```
3. **Configure GitHub Actions secret:**
   - In GitHub repository **Settings → Environments → `production`**, add secret `SOPS_AGE_KEY` containing the full `AGE-SECRET-KEY-...` line from `keys.txt`.
   - When `deploy/secrets/production.enc.yaml` is committed to `main`, `.github/workflows/deploy-production.yml` decrypts it in memory, bulk-updates Coolify (`PATCH /api/v1/applications/{uuid}/envs/bulk`), and triggers the deployment. (If `deploy/secrets/production.enc.yaml` is not present, the workflow skips sync cleanly.)
4. **Ongoing edits:**
   ```bash
   sops deploy/secrets/production.enc.yaml
   ```

## 3. Deploy and initialize

Deploy the Compose resource. `core-init` is an intentional one-shot container: it runs the migration command and then the existing idempotent IAM seed using the exact Core release image. It must exit 0 before Core starts. Restate hosts and event/unlink settings are disabled only for this init process. Core's running API has signed Restate enabled. If migration fails, inspect sanitized init logs and correct the cause before retrying. A successful one-shot is not a failed long-running service; check how the installed Coolify version reports it.

After both SDK hosts start, register through the **private** Restate Admin API (`http://restate:9070`) from the same Compose network. For example use a trusted temporary HTTP client container on that network; do not publish the admin port. Follow the existing `scripts/lib/deployment.py::register` contract:

| Deployment URI | Expected services (public flag) |
|---|---|
| `http://core-backend:9080` | `IncidentInvestigationIngress` (true), `IncidentInvestigationWorkflow` (false), `SchedulingOrchestrationIngress` (true), `MaintenanceWindowWorkflow` (false), `PmScheduleWorkflow` (false), `ProactiveSchedulingScanWorkflow` (false) |

For each URI, POST `/deployments` with `{"uri":"<URI>","dry_run":true,"force":true}` and verify service names and visibility. Check `/services/<name>` before registering. If all are missing, POST `/deployments` with `{"uri":"<URI>"}` only. If all exist, verify URI and handler sets match; if partial or incompatible, stop and reconcile explicitly. Never force actual registration or remove existing Restate data. Public service flags refer to Restate's internal ingress, not internet exposure.

## 4. Acceptance before frontend handoff

- Core `/health/live` and `/health/ready` through HTTPS; Fleet `/health/ready` internally with the Fleet CA. Confirm migrations and seed completed and Atlas runtime access succeeds.
- Verify all Core Restate definitions, actual service URIs and visibility; exercise a safe orchestration smoke test before declaring orchestration ready.
- Check `/api/docs`, `/api/v1/auth/login`, mandatory initial password change, authorized API reads, browser CORS/login/refresh against the real frontend origin. Deliver the initial credential securely.
- Verify no private service port is publicly reachable. Back up Restate state and deployment-specific key material. Enrollment/OpAMP access from remote agents, OTLP ingress and observability remain deferred; do not issue real enrollment invitations until the advertised endpoint is reachable and validated.

No production rollout has been executed by this patch. Coolify UI behavior, host file permissions, Atlas connectivity, and runtime registration are deployment acceptance checks. Do not use `down -v` or global prune.

## 5. Tailscale Private Management Plane (Telemetry Agent / DC Rack Nodes)

When connecting native `telemetry-agent` rack nodes over Tailscale (zero public management/telemetry ports):

### 5.1 Coolify environment variables

In the **Backend** Coolify resource (`deploy/compose.production.yaml`):

- `TAILSCALE_BIND_ADDRESS`: Private Tailscale IPv4 address of the OVH host (binds Fleet `28081`, OpAMP `28082`, and `otlp-ingress` `14319` strictly on the Tailscale interface).
- `FLEET_OPAMP_ENDPOINT`: `wss://<OVH-TAILSCALE-HOST>:28082/v1/opamp` (e.g. `wss://ar-imms-ovh-sg-01.tailfd1840.ts.net:28082/v1/opamp`).
- `OTLP_INGRESS_GATEWAY_ORIGIN`: `http://<OVH-TAILSCALE-IP>:4318` (targets `otel-gateway`'s `otlp/managed` receiver on the shared OVH host).

In the **Observability** Coolify resource (`deploy/compose.observability.production.yaml`):

- `OTEL_BIND_ADDRESS`: Private Tailscale IPv4 address of the OVH host so `otel-gateway` listens on `:4318`, `:4327`, and `:4328` on the Tailscale interface without exposing them publicly.

### 5.2 Reissue Tailscale server certificates on OVH

Before redeploying, run the idempotent reissue helper on the OVH host to add the Tailscale MagicDNS hostname and Tailscale IPv4 SANs to `fleet/server` and `ingress/server` and install all 11 runtime PKI files under `/opt/ar-imms/pki` (`65532:65532`, mode `400`) without altering Root CAs or client certificates:

```bash
sudo bash scripts/reissue-tailscale-server-certs.sh \
  --tailscale-host ar-imms-ovh-sg-01.tailfd1840.ts.net \
  --tailscale-ip <OVH-TAILSCALE-IP>
```

### 5.3 Rack node onboarding (`telemetry-agent`)

1. Copy **only** the two public root CA certificates from OVH to each rack node (never copy `.key` files):
   - `/opt/ar-imms/pki/ca/fleet/root.crt` → e.g. `fleet-root.crt`
   - `/opt/ar-imms/pki/ca/ingress/root.crt` → e.g. `ingress-root.crt`
2. Issue an invitation token via Core Backend (`/api/docs` or authenticated `POST /api/v1/fleet/enrollment-tokens`).
3. On the rack node (Windows Administrator PowerShell or Linux root shell, connected to the same tailnet):

```powershell
agentctl install `
  --opamp-server-url "wss://ar-imms-ovh-sg-01.tailfd1840.ts.net:28082/v1/opamp" `
  --gateway-endpoint "https://ar-imms-ovh-sg-01.tailfd1840.ts.net:14319" `
  --otlp-ca-file "C:\path\to\ingress-root.crt" `
  --env prod

$env:AR_IMMS_FLEET_INVITATION_TOKEN = "<invitation-token>"
agentctl enroll `
  --fleet-origin "https://ar-imms-ovh-sg-01.tailfd1840.ts.net:28081" `
  --fleet-ca-file "C:\path\to\fleet-root.crt" `
  --provision-supervisor

agentctl status
```

### 5.4 Remote Binary Upgrades (Cloudflare R2 Artifacts)

`fleet-manager` signs short-lived AWS SigV4 pre-signed `GET` URLs against a private Cloudflare R2 bucket for `ar-imms-otelcol` binary upgrades (`POST /api/v1/fleet/agents/{agentId}/restart` with `upgrade_binary: true`). Set the following optional environment variables on the **Platform** deployment when enabling remote upgrades:

- `FLEET_ARTIFACTS_S3_ENDPOINT`: `https://<cloudflare-account-id>.r2.cloudflarestorage.com`
- `FLEET_ARTIFACTS_PUBLIC_ENDPOINT`: Optional public R2 custom domain or same R2 endpoint reached by rack agents (`https://...`).
- `FLEET_ARTIFACTS_S3_REGION`: `auto` (default in `deploy/compose.production.yaml`).
- `FLEET_ARTIFACTS_S3_BUCKET`: Private R2 bucket name (defaults to empty in `deploy/compose.production.yaml` so remote binary upgrades remain disabled until R2 settings are provided, e.g., `ar-imms-artifacts`).
- `FLEET_ARTIFACTS_S3_USE_PATH_STYLE`: `false` (default for Cloudflare R2).
- `FLEET_ARTIFACTS_S3_ACCESS_KEY_ID` / `FLEET_ARTIFACTS_S3_SECRET_ACCESS_KEY`: Scoped R2 API token credentials with object read permission.
- `FLEET_ARTIFACTS_PRESIGN_TTL`: Pre-signed URL TTL (default `15m`).
- `FLEET_PACKAGE_RELEASES_FILE` or `FLEET_PACKAGE_RELEASES_JSON`: Optional release manifest seed loaded on startup into `fleet_package_releases`.

## 6. High-Availability (Multi-Replica) Deployment

For production deployments requiring N+1 control-plane and ingress redundancy:

1. Use the HA overlay alongside `deploy/compose.production.yaml`:

```bash
docker compose -f deploy/compose.production.yaml -f deploy/compose.ha.yaml up -d
```

2. This topology runs:
   - A 3-node NATS JetStream cluster (`nats`, `nats-2`, `nats-3`) with `FLEET_NATS_STREAM_REPLICAS=3` for `FLEET_EVENTS`, `FLEET_COMMANDS`, and the `fleet_leaders` KV lease bucket (single active sweeper leader at a time).
   - 2 replicas each of `fleet-manager` and `otlp-ingress` fronted by `ha-proxy` (`configs/ha/nginx-stream.conf`) for L4 TLS/mTLS passthrough on ports `28081`, `28082`, and `14319`.

