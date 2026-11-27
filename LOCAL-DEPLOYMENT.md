# Clean local deployment — Slice 02

Run PowerShell 7 from `ar-imms-infra`. This deploys a fresh seven-service stack with Compose-managed networks and four new named volumes. No data is imported. Production and Linux are not covered.

## Prepare

Keep the provisioned `generated/pki-three` PKI. Merge this package into the repository. Delete the obsolete migration runbook and temporary integration overrides if previously added (not required by this deployment).

```powershell
Copy-Item .\deploy\.env.example .\deploy\.env
Copy-Item ..\core-backend\.env.local .\deploy\env\core.env
Copy-Item ..\core-backend\.temp\fleet-mtls\fleet.env .\deploy\env\fleet.env
```

The latter two copies are optional shortcuts to valid application settings, not data migration. Alternatively populate the example files with valid fresh secrets using the application configuration contracts. Do not leave required keys blank. Check local files for duplicate Compose-owned settings and obsolete inline TLS credentials; preserve correct PEM formatting. Set a strong fresh `GRAFANA_ADMIN_PASSWORD` in `deploy/.env`. Do not paste secrets or commit actual env files. Verify `generated/` is ignored by Git, and protect secret files with host ACLs.

```powershell
git check-ignore -v deploy/.env deploy/env/core.env deploy/env/fleet.env generated/pki-three/ca/client/root.key
git ls-files -- deploy/.env deploy/env/core.env deploy/env/fleet.env generated/
```

The latter must print nothing. Review Docker build contexts and dockerignore rules so local secret files are not inadvertently copied into build stages.

## Preflight

```powershell
Set-Location .\deploy
docker compose -f compose.yaml -f compose.local.yaml config --quiet
docker compose -f compose.yaml -f compose.local.yaml config --services
docker compose -f compose.yaml -f compose.local.yaml pull mongodb otel-gateway prometheus grafana
docker compose -f compose.yaml -f compose.local.yaml build core-backend fleet-manager otlp-ingress
```

Third-party digest references were supplied by the local inventory and have not been verified against registry manifests. If a pull fails, inspect the existing image `RepoDigests` and replace with a valid immutable registry reference; do not silently upgrade. Stop on any failure.

```powershell
docker compose -f compose.yaml -f compose.local.yaml run --rm --no-deps --entrypoint sh fleet-manager -ec 'test -r /run/fleet/tls/server.crt && test -r /run/fleet/tls/server.key && test -r /run/fleet/tls/client-ca.crt'
docker compose -f compose.yaml -f compose.local.yaml run --rm --no-deps --entrypoint sh core-backend -ec 'test -r /run/fleet/tls/core-client.crt && test -r /run/fleet/tls/core-client.key && test -r /run/fleet/tls/fleet-ca.crt'
docker compose -f compose.yaml -f compose.local.yaml run --rm --no-deps --entrypoint sh otlp-ingress -ec 'test -r /run/otlp-ingress/server.crt && test -r /run/otlp-ingress/server.key && test -r /run/otlp-ingress/fleet-client.crt && test -r /run/otlp-ingress/fleet-client.key && test -r /run/otlp-ingress/fleet-ca.crt'
```

Do not run as root to bypass mount failures.

## Start fresh

Stop the old Agent and legacy application containers first, then infrastructure. These commands do not delete old data.

```powershell
docker stop core-backend-core-backend-1 ar-imms-observability-otlp-ingress-1 fleet-manager-fleet-manager-1
docker stop ar-imms-observability-otel-gateway-1 ar-imms-observability-grafana-1 ar-imms-observability-prometheus-1 core-backend-mongodb-1
```

Verify that the old stack is stopped and no other containers occupy the configured host ports. Check `docker volume ls --filter name=ar-imms_` before first start; pre-existing volumes with the new project names would prevent a clean reset. The four expected new volume names are `ar-imms_mongodb-data`, `ar-imms_mongodb-config-data`, `ar-imms_prometheus-data`, `ar-imms_grafana-data`. If they already exist, inspect their ownership and remove only those explicitly intended for reset, after stopping their consumers. Never use global prune.

```powershell
docker compose -f compose.yaml -f compose.local.yaml up -d --no-build
docker compose -f compose.yaml -f compose.local.yaml ps
```

Verify MongoDB primary, service logs (redact secrets), Fleet TLS health, Gateway health, Core bootstrap requirements, Grafana login and Prometheus targets. Health alone is not mTLS acceptance; run actual business and credential-introspection integration tests next. Re-enroll Agents after Slice 03; old credentials and trust do not carry over to a new database.

## Cleanup after acceptance

Remove legacy stopped containers and their explicitly identified volumes only if no other consumers exist. Remove superseded Compose files and migrated observability configs after auditing references; preserve service Dockerfiles, dockerignore files and independent test harnesses. Do not remove unrelated Docker resources. Production Compose remains out of scope.
