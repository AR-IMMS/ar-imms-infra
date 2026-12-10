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
