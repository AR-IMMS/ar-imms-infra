# FM11-A / TA1 — isolated real deployment

Prerequisites: current centralized `deploy/compose.yaml` and
`compose.local.yaml` (including signed Restate 1.8.1-hotfix.3 and the Fleet
Restate Host from FM10); Core TA1 patch; Docker Compose >= 2.24.4; PowerShell
7.2+; OpenSSL; locked Core/Fleet build dependencies. The overlay uses `!override`
to replace normal port mappings and runtime env files rather than merge them.
Use only local test PKI. The existing local Three-CA bundle may be reused for
TA1; the Restate signing identity, Fleet escrow key and Core IAM RSA keys are
separate. The normal project and its volumes are never reset by this runbook.

## 1. Provision test identities

At the infra repository root, ensure `generated/restate/` and
`deploy/env/*.env` are ignored by Git. The initializer refuses to generate
secrets at unignored or tracked paths and preserves existing nonempty keys.

```powershell
.\tests\durability\initialize.ps1
```

The generated files are `deploy/env/durability.env`, `fleet.durability.env`,
`core.durability.env`, and `generated/restate/durability/signing-key.pem`.
Do not commit them. No initial admin password is stored by the initializer.
The local key files rely on host file permissions; restrict access. Set
`PKI_DIR` in `env/durability.env` if using a distinct local test Three-CA bundle.

## 2. Bootstrap the isolated Restate server

From `deploy/`, use these arguments for **every** durability Compose command:

```powershell
$dc = @('--env-file', '.env', '--env-file', 'env/durability.env', '-p', 'ar-imms-durability', '-f', 'compose.yaml', '-f', 'compose.local.yaml', '-f', 'compose.durability.yaml')
docker compose @dc version
docker compose @dc config --quiet
docker compose @dc up -d mongodb restate
docker compose @dc ps
docker compose @dc logs --tail 100 restate | Select-String 'publickeyv1_'
```

Wait until MongoDB is healthy and Restate is running. Copy the **isolated**
Restate public key into `DURABILITY_RESTATE_IDENTITY_KEYS` in
`env/durability.env`. Do not use the normal cluster's public key. Do not start
Fleet or the test caller until the real public key is configured. The normal
cluster's node identity remains unchanged; the isolated node is permanently
named `ar-imms-durability-01`.

## 3. Build and bootstrap the real services

```powershell
docker compose @dc build fleet-manager core-backend fleet-durability-caller
docker compose @dc up -d fleet-manager otel-gateway
docker compose @dc run --rm --no-deps core-backend node dist/app/commands/migrate-mongodb.js
$env:IAM_BOOTSTRAP_PASSWORD = Read-Host -MaskInput 'New isolated admin bootstrap password (at least 12 characters)'
docker compose @dc run --rm --no-deps -e IAM_BOOTSTRAP_PASSWORD core-backend node dist/modules/iam/scripts/seed-initial-admin.js
Remove-Item Env:IAM_BOOTSTRAP_PASSWORD
docker compose @dc up -d core-backend fleet-durability-caller
docker compose @dc ps
```

Use the actual built migration/seed entrypoints if the Core distribution layout
has changed. They must run against the isolated Core database, not the normal
project. Existing test admin accounts are not reset. Log in through
`http://127.0.0.1:38080/api/v1/auth/login` with the isolated username/password,
perform `POST /api/v1/auth/change-password` if required, then log in again for
a fresh access token. Do not print or share credentials or token responses.

## 4. Register deployments

Register once against the isolated Admin API (39070, **not** 9070).

```powershell
Invoke-RestMethod -Method Post -Uri 'http://127.0.0.1:39070/deployments' -ContentType 'application/json' -Body '{"uri":"http://fleet-manager:9081"}'
Invoke-RestMethod -Method Post -Uri 'http://127.0.0.1:39070/deployments' -ContentType 'application/json' -Body '{"uri":"http://fleet-durability-caller:19080"}'
Invoke-RestMethod 'http://127.0.0.1:39070/services/FleetIdentityLifecycle' | ConvertTo-Json -Depth 20
```

On repeated setup, inspect existing deployment metadata instead of blindly
forcing a registration. Fleet must remain private. The caller is public only
within the isolated test ingress and is never registered on the normal cluster.
No test caller port is published to the host.

Run the Core TA1 smoke as documented in its test directory. Save sanitized
results and fixture/operation IDs. The test runner checks isolation before
mutations. If a request times out, Restate may still execute it: do not delete
or automatically compensate the fixture. For teardown, use `docker compose
@dc stop` to preserve evidence and free RAM. The normal project, its MongoDB
and Restate journal are not touched. Do not use `down -v` on the normal project.

## Host ports (loopback only)

| Component | Test host port |
|---|---:|
| MongoDB | 37017 |
| Core HTTP | 38080 |
| Fleet HTTPS | 38081 |
| Fleet OpAMP | 38082 |
| Fleet gRPC (host test clients only) | 38083 |
| Restate ingress | 38000 |
| Restate admin | 39070 |
| OTLP ingress | 34319 |
| Gateway health | 34133 |
| Grafana | 33000 |

G01.2: Core uses `fleet-manager:18083` on the Compose network. Updated
host-side Core durability clients use `127.0.0.1:38083` with the existing
Fleet CA and Core client certificate/key; the server certificate must contain
that IP SAN. Retain port 38081 for Agent enrollment/recovery and ingress
introspection tests, not Core lifecycle RPCs. Remove obsolete
`FLEET_MANAGER_BASE_URL` from any manually maintained durability env file.
Rebuild both compatible applications before running these suites; migrate the
Core test helpers rather than deleting the old durability scenarios.

Core and Fleet use `ar_imms_core_durability_test` and
`ar_imms_fleet_durability_test`. Compose-managed volumes/networks are scoped by
the `ar-imms-durability` project. TA1 does not require starting Grafana, Tempo,
Prometheus or the native telemetry agent. The later TA2–TA4 work will expand
coverage without running destructive tests against the normal demo stack.
