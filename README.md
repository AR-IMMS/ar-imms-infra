# AR-IMMS Infrastructure

Canonical local deployment for Core Backend, Fleet Manager and Telemetry Agent. Keep all four repositories as siblings. The normal stack uses real MongoDB, Restate, Core, Fleet, OTLP ingress and observability containers.

## Quick start

Prerequisites: GNU Make, Git, Docker with Compose >= 2.24.4, Python 3.10+, OpenSSL 3.x, Smallstep CLI 0.31.0. Windows: PowerShell 7.4+ and NTFS ACL support. Ubuntu: Bash, jq and GNU coreutils. Use `scripts/install-tools.ps1` or `scripts/install-tools.sh` if PKI tools are missing; inspect those installers before executing. No automatic privileged installation in bootstrap.

From `ar-imms-infra`:

```sh
make setup
make up
make down
```

These commands default to the normal stack. Add `PROFILE=durability` for the isolated test stack. `make down` stops containers without deleting volumes.

For existing PKI, bootstrap can validate and reuse runtime certificates without the CA password. Supply `--pki-password-file <path>` for full CA-key validation. Do not generate a replacement password for an existing CA. See [LOCAL-DEPLOYMENT.md](LOCAL-DEPLOYMENT.md) for migration, repeat runs and troubleshooting.

| Local service | Default endpoint |
|---|---|
| Core API / Swagger | http://localhost:18080/api/v1 / http://localhost:18080/api/docs |
| Fleet HTTPS | https://127.0.0.1:28081 |
| Fleet OpAMP | wss://127.0.0.1:28082/v1/opamp |
| Fleet gRPC (Compose only, mTLS) | fleet-manager:18083 |
| OTLP ingress | https://127.0.0.1:14319 |
| Grafana | http://localhost:13000 |
| Restate Admin | http://localhost:9070 |

Only Core's human-facing API is intended for frontend use. Local service ports bind to loopback. The normal runtime enables the accepted unlink API with signed Restate and authenticated submission. No durability overlay, fault injection or test caller is used.

Tests: `python -m unittest discover -s tests/bootstrap -v`. Runtime acceptance, architecture, public API and release limitations are consolidated in [SYSTEM-ACCEPTANCE.md](SYSTEM-ACCEPTANCE.md).

## Coolify observability

Create a separate Git-backed Docker Compose application with base directory
`/deploy` and Compose location `/compose.observability.production.yaml`.
Set `GRAFANA_ADMIN_PASSWORD` and `TAILSCALE_BIND_ADDRESS` in Coolify; Grafana
listens on port 13000 of that private host address. Restrict access to
authorized users. The initial admin password is not rotated by changing the
environment variable after Grafana's database has been initialized.

Compose builds the configuration files from `configs/observability/` into the
service images, avoiding host bind mounts outside the Coolify application
directory. Coolify needs access to `configs/observability/` as the build context.
Named volumes store Prometheus, Grafana, Tempo and Loki data; preserve and back
them up across deployments. Image overrides and `PROMETHEUS_RETENTION` are
optional; defaults match `deploy/.env.example`. Check image architecture and
production capacity before deployment.

The gateway's unauthenticated platform OTLP ports 4327 (gRPC) and 4328 (HTTP)
bind to loopback by default. For cross-host collection, set `OTEL_BIND_ADDRESS`
to a private host address reachable over a protected network and restrict access
with firewall rules. Do not expose these ports publicly. Configure producers
separately: the backend production stack does not export telemetry by default.
Managed-agent OTLP ingress, host metrics, and alert routing are not provided by
this resource. See `docs/MULTI-VPS-IMPLEMENTATION-PLAN.md` Phase 5 for remaining
production requirements.
