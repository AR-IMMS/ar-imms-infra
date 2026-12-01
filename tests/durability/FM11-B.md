# FM11-B — Isolated recovery acceptance

## Safety and prerequisites

- Core and Fleet ordinary test/build/lint gates passed; apply the verification patches.
- Reuse the D04/D02 `ar-imms-durability` project and its existing secrets, test users,
  Mongo replica set, signing identity, caller and volumes. No normal bootstrap overlay.
- Do not rotate keys, clear databases, delete journals or run `down -v`.
- Do not expose Admin/Ingress or test-only fault controls publicly.
- All commands below run from `ar-imms-infra/deploy` unless otherwise noted.

## 1. Rebuild isolated services

Reuse the environment from the previous D04/D02 session. If needed, restore the
existing process secrets from your protected configuration; do not generate new
values for an existing deployment. `initialize-fleet-events.ps1` is for fresh
keys, not recovery. The expected variables are `FLEET_ENROLLMENT_EVENT_KEY`,
`FLEET_OPERATION_SUBMISSION_KEY`, and `DURABILITY_RESTATE_IDENTITY_KEYS`.

```powershell
$dc = @('--env-file','.env','--env-file','env/durability.env',
  '-p','ar-imms-durability','-f','compose.yaml','-f','compose.local.yaml',
  '-f','compose.durability.yaml','-f','compose.fleet-events.durability.yaml',
  '-f','compose.durability.faults.yaml')
docker compose @dc config --quiet
```

Before replacing a deployment, stop test submissions and check existing isolated
invocations. Fail closed if the query is unsupported, the status is ambiguous,
or any invocation remains unresolved. Preserve pending invocations for recovery.

```powershell
$admin = 'http://127.0.0.1:39070'
$pending = Invoke-RestMethod -Method Post -Uri "$admin/query" `
  -Headers @{Accept='application/json'} -ContentType 'application/json' `
  -Body '{"query":"SELECT id,target,status FROM sys_invocation WHERE status <> ''completed'' LIMIT 20"}'
if ($null -eq $pending.rows -or @($pending.rows).Count -gt 0) { throw 'Check isolated pending invocations before upgrade.' }
```

```powershell
docker compose @dc build core-backend fleet-manager fleet-durability-caller
docker compose @dc up -d --no-deps fleet-manager core-backend fleet-durability-caller
docker compose @dc ps
```

Run the established D04/D02 Core Mongo migration command if migrations are pending.
No new database schema migration is added by the verification patches.
Discover the updated Core deployment with `POST /deployments` on the isolated
Admin API, using `{"uri":"http://core-backend:9080","force":true,"dry_run":true}`.
Verify the manifest, private workflow/event handlers, and no pending invocations
again before replacing the existing registration. Register with `force:true`
only for the already registered URI after those checks; use ordinary registration
for a new URI. Fleet and caller definitions are unchanged. See FLEET-EVENTS.md.

## 2. Run the batch

Login to the isolated Core at port 38080. Obtain fresh access tokens for its
admin and an authenticated principal without `agent:manage`. Keep them only in
process environment, never print or commit them.

```powershell
$env:DURABILITY_CORE_TOKEN = Read-Host 'Isolated admin token' -MaskInput
$env:DURABILITY_READONLY_TOKEN = Read-Host 'Isolated restricted token' -MaskInput
$env:DURABILITY_FLEET_CA_FILE = (Resolve-Path '../generated/pki-three/ca/fleet/root.crt').Path
$env:DURABILITY_TEST_ENABLED = 'true'
$env:DURABILITY_FLEET_API_ENABLED = 'true'
$env:DURABILITY_CRASH_TEST_ENABLED = 'true'
..\tests\durability\run-fm11b.ps1
```

The runner checks isolation and executes three suites sequentially. It stops on
failure. Existing scenarios use real APIs; the internal maintenance command and
Core transaction failure cases compose production adapters in the test process.
They do not introduce a test HTTP route or write fixtures directly to Mongo.

```mermaid
flowchart TD
    A[Isolation and registration checks] --> B[Public API regression]
    B --> C[TA5 Core outage and dispatcher crash]
    C --> D[TA7 Exact unlink crash barriers]
    D --> E[TA6 Real Mongo rollback and lost result]
    E --> F[TA8 Gate concurrency and maintenance]
    F --> G[TA9 Retained terminal outcome assertions]
    G --> H[P0 batch evidence]
```

| Evidence | Expected |
|---|---|
| Outbox lease after crash | Same owner and deadline; real worker recovers after expiry |
| Restate accepted event, lost Fleet receipt | One binding and one audit fact |
| Core rollback / lost commit result | Atomic state and idempotent replay |
| Original unlink invocation | Pending at barrier; completes without resubmission |
| Historical unlink | Replacement generation remains active |
| Maintenance | No orphan binding; stale compensation cannot reopen gate |
| Terminal outcome | Exactly one persisted completed result |

A reached marker is not sufficient: the crash runner also verifies the marker is
still live and the expected persisted state before killing the isolated process.
On failure, retain fixture identifiers and markers. Restore stopped services only;
never manually reopen uncertain gates or replay mutations with new operation IDs.

## 3. Release gate

- Pause visibility and actual journal expiration are deferred, not verified.
- Core rollback/lost-result tests inject errors at real adapter boundaries;
  Fleet and Core container crash cases are separate distributed tests.
- After isolated acceptance, run normal bootstrap and authenticated smoke on
  the normal stack, with no fault overlay. Check existing normal Restate
  invocations before upgrading registration. Keep public unlink disabled until
  acceptance and explicit release approval.
- D03 native Agent telemetry and VPS exposure checks remain separate gates.
