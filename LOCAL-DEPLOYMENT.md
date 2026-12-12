# Normal infrastructure bootstrap (E02)

## Workspace and ownership

```
projects/
  ar-imms-infra/          # only deployment owner
  core-backend/
  fleet-manager/
  telemetry-agent/
```

Consumer repositories use the same `shared/infra` submodule path. `infra/` is already occupied by the Agent's observability build context. Copy the three canonical files from `templates/consumer/` into each consumer's `scripts/` (or apply the supplied consumer patch). Commit and push the canonical Infra revision first. Run `scripts/setup-infra.ps1` or `scripts/setup-infra.sh` from a consumer. The remote is `https://github.com/AR-IMMS/ar-imms-infra.git`; confirm that this is the published repository before first setup. Review and commit `.gitmodules` and the gitlink yourself. Setup never pulls a newer pin implicitly. A conflicting existing path or revision stops setup. The standalone canonical checkout and submodule revision must match.

Run the canonical bootstrap, then optionally `scripts/setup-infra.ps1 --configure-local` from a consumer. Local projection supplies Core IAM key pair, CSRF, MongoDB address/name, browser origins; Fleet receives escrow encryption key and MongoDB address/name. It preserves developer settings and rejects a conflicting nonempty managed value. It is not a full native orchestration profile: Fleet uses process environment (configure your IDE or shell to load `.env.local`), Core reads `.env.local`, and Agent uses native CLI-managed state. Do not run duplicate native application instances against the same normal deployment. Docker is the integration target. Do not copy private keys into Agent or frontend. Exclude `shared/infra/` from all consumer Docker build contexts (`.dockerignore`).

## First run and repeat

1. Confirm clean/trusted checkouts and the normal project name `ar-imms`. Stop conflicting legacy stacks without deleting volumes. Ensure host Docker access and sibling source build contexts exist.
   Ingress uses `INGRESS_BUILD_CONTEXT`, independently of the Agent checkout. The default pins the restored ingress source to `c36ae57ce21b85eefab89dee6bf560eeec5bb84b`. Override it in `deploy/.env` with a trusted separate checkout (relative to `deploy/` or absolute), or an HTTPS Git context pinned to a full commit. The selected source must contain `infra/observability/otlp-ingress/Dockerfile` and its complete build inputs. Remote builds require Docker BuildKit access to the repository. Existing `TELEMETRY_BUILD_CONTEXT` settings no longer select ingress source.
2. Run `./scripts/bootstrap.sh` or `./scripts/bootstrap.ps1`. For previously provisioned PKI optionally append `--pki-password-file <original-protected-file>` for full CA-key validation. Without it, existing runtime certificates are checked read-only. Use the same password file on every repeat, or store it at `generated/pki-root.pass` with appropriate permissions. Missing original key material with existing volumes fails closed.
3. Bootstrap merges missing settings from tracked templates, creates IAM RSA pair, independent event/operation keys, recovery and escrow keys, CSRF, initial admin password and Grafana password. It preserves actual existing values, adopts an existing matching IAM pair, and writes ignored files. Existing bootstrap credentials are not automatically rotated. Keep these files private; protect your workspace and back them up securely. The strict single-line dotenv parser accepts JSON-quoted or simple literal values, including escaped PEM newlines; it rejects duplicate entries and dollar interpolation. Reconcile unsupported legacy formatting locally, never paste secrets into support logs.
4. Reuse or provision the three-CA PKI and Ed25519 signing identity. Existing PKI is validated using the original password when available; otherwise runtime-only validation checks chains, validity, SANs, EKUs and leaf key pairs. CA private keys and Windows ACLs are not checked in runtime-only mode. No automatic renewal or rotation. Restate public identity comes from the real normal server startup logs, not a guessed encoding. Existing mismatched identities stop startup.
5. Validate Compose and start dependencies. Build Core, Fleet and ingress. Execute actual Core migration and seed commands (existing admin is preserved). Start applications and discover/register the five expected Restate definitions. Dry-run discovery may use `force:true` only with `dry_run:true`; actual registration never forces replacement. Partial or incompatible existing registrations stop; inspect Restate Admin and plan explicit upgrade. Before running bootstrap against existing applications, quiesce user/Agent operations and ensure no incompatible in-flight workflows; this local script does not implement a production rolling upgrade.
6. Verify Core and TLS Fleet readiness, Gateway, Grafana, Mongo primary, service inventory and Restate visibility. `READY` means those checks passed, not that native Agent telemetry or the full business durability suite passed.

### Runtime files

- `deploy/.env`: ports, build contexts, deployment settings, CSRF/Grafana secrets.
- `deploy/env/core.env`: Core IAM keys, initial admin configuration and event/operation keys.
- `deploy/env/fleet.env`: Fleet escrow key and matching event key.
- `generated/iam`, `generated/restate`, `generated/pki-three`: protected key/certificate material.

Never commit any of these. Do not use env dumps or Compose config without `--quiet` in shared logs. Windows ACLs must permit Docker Desktop to read mounted runtime certificates; do not grant broad access or run services as root as a workaround. Keep all existing database and Restate volumes. A stale bootstrap lock at `generated/.bootstrap.lock` may be removed only after confirming no bootstrap is running.

## G01.2 Core–Fleet transport cutover

Requires matching G01.2 Core and Fleet source builds, pinned to the same shared
contract revision. Core connects to `fleet-manager:18083` over gRPC/mTLS on the
existing application network. Fleet listens on `0.0.0.0:18083` in its container;
normal Compose intentionally does not publish this port. Existing Fleet HTTPS,
OpAMP, Restate and OTLP ingress endpoints and ports are unchanged.

Reuse the existing read-only Fleet server certificate/key, Client CA, Core
client certificate/key and Fleet CA mounts. Verify the Fleet server DNS SAN
`fleet-manager`, server/client EKUs, validity and Core client CN matching
`CORE_CLIENT_CN`. Fleet must require a verified client certificate and authorize
only the Core identity on gRPC, not the ingress identity. No new CA, proxy or
certificate variables. Bootstrap removes the obsolete Core HTTP target setting;
Compose owns the new gRPC target.

Before starting, use a fresh isolated development state or explicitly reconcile
old Fleet schema, Core bindings, pending operations, outbox and Restate journal.
Do not replay old credential-ID lifecycle operations against the new contract.
Do not automatically delete volumes or data. Never use this procedure as a
production migration.

After both builds are available, validate Compose with `config --quiet`, then
verify a real authenticated RPC from Core, missing/incorrect client cert,
valid ingress client cert rejection and wrong server hostname rejection. A
Fleet HTTPS readiness response alone is not evidence of gRPC compatibility.
Run the updated isolated durability and native Agent tests before release.

## Normal Compose commands

From `deploy/`:

```powershell
$dc = @('--env-file','.env','-p','ar-imms','-f','compose.yaml','-f','compose.local.yaml','-f','compose.bootstrap.yaml')
docker compose @dc ps
docker compose @dc stop
```

Restart using bootstrap. Never use `down -v`, global prune, or mix durability/production overlays into this command. Existing durability instructions remain separate. This automation is local-only; production requires its own deployment-specific secret and certificate management.

## Ticket + Zammad profile (`PROFILE=ticket`)

To start the normal stack with a self-contained local Zammad instance and Core's Ticket APIs enabled (`TICKET_API_ENABLED=true`):

```powershell
make setup PROFILE=ticket
make up PROFILE=ticket
make down PROFILE=ticket
```

This adds `deploy/compose.ticket.yaml` (PostgreSQL, Redis, Memcached, Zammad Rails/Scheduler/Websocket/Nginx on an internal `zammad-private` network, plus `ticket-evidence` volume ownership init) and provisions `deploy/env/ticket.env` (gitignored) with an auto-seeded `AR-IMMS-P0` group, `arimms_business_owner` Ticket attribute, service/customer users, API token, and evidence signing key. `make up` (`PROFILE=normal`) and `PROFILE=durability` are unaffected.

## Read-Only AI SRE Agent (`sre-agent`, Phase 3)

`sre-agent` runs as an internal FastAPI service built from `ar-imms-data-platform` (`SRE_AGENT_BUILD_CONTEXT=../../ar-imms-data-platform`) connected to `observability` (read-only HTTP `GET` to Prometheus, Loki, Tempo, and outbound LLM access) and the internal `sre-agent` bridge network shared with `core-backend`.

- Bootstrap automatically enables `INCIDENT_AUTO_INVESTIGATION_ENABLED=true`, generates matching `SRE_AGENT_DISPATCH_TOKEN`, `MONITORING_SRE_AGENT_TOKEN`, and `INCIDENT_INVESTIGATION_SUBMISSION_KEY`, and writes gitignored `deploy/env/sre-agent.env`.
- Set `GEMINI_API_KEY` inside `deploy/env/sre-agent.env` to use `gemini-2.5-flash`; leave it empty to run the offline `deterministic-baseline-v1` fallback without an LLM key. Never commit real keys or `.env` files.

### Explicit Restate Handler Upgrade on Already-Running Stacks

Fresh bootstraps automatically register `IncidentInvestigationIngress` (public, HMAC-authenticated) and `IncidentInvestigationWorkflow` (private). If upgrading an **already-running** Restate deployment that previously registered `core-backend:9080`:

```powershell
curl.exe -X POST http://127.0.0.1:9070/deployments -H "Content-Type: application/json" -d '{"uri":"http://core-backend:9080","force":true}'
```

Then confirm both new services appear in `GET http://127.0.0.1:9070/services`.

## Verification and frontend handoff

```powershell
python -m unittest discover -s tests/bootstrap -v
.\scripts\bootstrap.ps1
.\scripts\bootstrap.ps1
.\scripts\bootstrap.ps1 --verify-only --frontend-smoke
```

On Ubuntu use `python3` and `./scripts/bootstrap.sh` with the same flags. The first and repeated runs must both succeed with original secrets and volumes; compare private-file hashes locally without publishing them. For a fresh initial admin, retrieve the credential securely from `deploy/env/core.env` and complete required password change via Core before authenticated smoke. `--frontend-smoke` prompts for an existing admin and validates the authenticated installation/binding list response envelope; no enrollment/unlink mutation is performed. Frontend gets Core API base URL and the checked-in Core `api/v1/agent-enrollment.yaml` contract. The normal deployment officially enables the public unlink mutation; signed Restate and authenticated submission remain mandatory. Never expose Restate ingress/Admin or internal Fleet mTLS to frontend or the public network.

See [SYSTEM-ACCEPTANCE.md](SYSTEM-ACCEPTANCE.md) for the accepted FM11-B and manual Windows D03 results, deferred evidence, and pending VPS release gate. Full D03 native Agent/OTLP flow and FM11-B durability remain separate from readiness smoke. Python tests verify provisioning, local projection and actual temporary Git submodules; registration tests simulate Admin API responses. Docker, Windows ACLs, live PKI generation and live Restate registration require runtime verification on target machines.
