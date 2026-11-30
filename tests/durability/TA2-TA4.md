# TA2–TA4 isolated durability execution

Prerequisite: TA1 passed and its isolated project is running with both Restate
deployments registered. Use the SAME Compose configuration, volumes and signing
key. Do not use `docker compose down -v` or recreate keys.

## 1. Shell setup

From infra `deploy/`, recreate the existing Compose arguments:

```powershell
$dc = @(
  '--env-file', '.env', '--env-file', 'env/durability.env',
  '-p', 'ar-imms-durability',
  '-f', 'compose.yaml', '-f', 'compose.local.yaml', '-f', 'compose.durability.yaml'
)
docker compose @dc config --quiet
docker compose @dc ps
```

Use `Resolve-Path` while still in `deploy/` (adjust only if the isolated stack
uses a different local test PKI bundle):

```powershell
$env:DURABILITY_FLEET_CA_FILE = (Resolve-Path '../generated/pki-three/ca/fleet/root.crt').Path
$env:DURABILITY_INGRESS_CA_FILE = (Resolve-Path '../generated/pki-three/ca/ingress/root.crt').Path
$env:DURABILITY_TEST_ENABLED = 'true'
```

Login to the isolated Core (`38080`) as the seeded test admin and assign the
access token to `DURABILITY_CORE_TOKEN` directly from the response. Never print
tokens, or put them in source, Compose env, or command line arguments. Refresh
it before each suite. Run TA2 from Core repository as described in its runbook.

## 2. TA3 fault image (only after TA2 PASS)

Fleet repo: verify ordinary build and test regression first. With Go 1.25.5:

```powershell
go test -tags fm11fault ./internal/contexts/identity/infrastructure/mongodb -run '^TestDurabilityFaultIsolationAndOneShot$' -count=1
go build -tags fm11fault ./cmd/fleet-manager
```

Back in infra `deploy/`:

```powershell
docker compose @dc -f compose.durability.faults.yaml config --quiet
docker compose @dc -f compose.durability.faults.yaml up -d --no-deps --build fleet-manager
docker compose @dc -f compose.durability.faults.yaml ps fleet-manager
```

The existing Fleet Restate URI and manifest are unchanged; existing registration
remains valid. Verify `/services/FleetIdentityLifecycle` at port 39070. Run TA3
from Core repository with explicit crash opt-in. If runtime fails, keep journal
and fixture state intact, inspect logs, and restore stopped services using this
same overlay. Do not run crash tests on the normal project.

## 3. TA4 ordinary image and protocol probe (after TA3)

Return to infra `deploy/`. Drop the fault overlay, recreate only isolated Fleet:

```powershell
docker compose @dc up -d --no-deps --build --force-recreate fleet-manager
docker compose @dc up -d otlp-ingress otel-gateway
docker compose @dc ps
```

Check Fleet uses `ar-imms-local/fleet-manager:durability` (not `:durability-faults`).

Fleet repo, build the test-only real protocol client outside the repository:

```powershell
$env:DURABILITY_OPAMP_PROBE = Join-Path $env:TEMP 'ar-imms-opamp-durability-probe.exe'
go build -o $env:DURABILITY_OPAMP_PROBE ./tests/durability/opamp-probe
```

The probe reads credentials on stdin and performs actual TLS WebSocket/protobuf
OpAMP requests. It is not the native Telemetry Agent MSI or Collector.
Run stress and runtime scripts in Core repository. Do not start heavy stress
until smoke passes. Native Agent and downstream telemetry verification remain
separate E2E gates; see Core runbook.
