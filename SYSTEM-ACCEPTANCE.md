# AR-IMMS integration baseline and acceptance

Status: local P0 implementation accepted on 2026-12-01; VPS release gate remains open.
Scope: Core, Fleet, native Telemetry Agent, Restate, MongoDB and the observability stack.
This document consolidates the implemented baseline, not an aspirational system design.

## Ownership and interfaces

| Owner | Responsibility |
|---|---|
| Core Backend | IAM/RBAC, Asset Topology, placement, business binding, lifecycle policy, public Fleet API and audit |
| Fleet Manager | Installation identity registry, invitations/exchanges, credential generation and revocation, enrollment gates, OpAMP, technical events |
| Native Telemetry Agent | Persistent local identity, protected credentials, Supervisor/Collector lifecycle and host telemetry |
| Restate | Durable invocation, workflow recovery and event delivery execution; not business source of truth |
| MongoDB | Owner-specific persistent Core and Fleet state, outbox and terminal outcomes |
| OTLP Ingress | TLS, bearer introspection against Fleet and authoritative `agent_id` attribution |
| OTel Gateway / Prometheus / Tempo / Grafana | Telemetry processing, metrics/traces storage and visualization |

```mermaid
flowchart LR
    U[Frontend] -->|Core public API| C[Core]
    C -->|Internal authenticated API| F[Fleet]
    C --> R[Restate]
    F --> R
    R -->|Private handlers| C
    R -->|Private handlers| F
    F -->|Durable enrollment events| R
    C --> CM[(Core Mongo state)]
    F --> FM[(Fleet Mongo state)]
    A[Native Agent] -->|Enrollment HTTPS and OpAMP WSS| F
    A -->|OTLP HTTPS bearer| I[OTLP Ingress]
    I -->|mTLS credential introspection| F
    I --> G[OTel Gateway]
    G --> P[(Prometheus)]
    G --> T[(Tempo)]
    P --> V[Grafana]
    T --> V
```

Core and Fleet use independent owner state, even when hosted in the same local MongoDB replica set. The frontend must not call Fleet internal endpoints, Restate ingress/Admin or MongoDB. Human access goes through Core. OpAMP and OTLP are separate control/data channels with distinct credentials.

## Enrollment and unlink

```mermaid
sequenceDiagram
    participant UI as Admin / Core API client
    participant C as Core
    participant F as Fleet
    participant A as Native Agent
    participant R as Restate
    participant I as OTLP Ingress
    UI->>C: Create mapped ACTIVE Node and invitation
    C->>F: Request invitation
    F-->>C: Invitation receipt and token
    C-->>UI: Invitation response
    UI->>A: Provide invitation securely
    A->>F: Exchange invitation over TLS
    F-->>A: Agent identity, OpAMP and OTLP credentials
    F->>R: Deliver committed enrollment outbox event
    R->>C: Synchronize business binding
    A->>F: Connect Supervisor via OpAMP
    A->>I: Export telemetry with OTLP bearer
    I->>F: Introspect bearer
    UI->>C: POST binding unlink
    C->>R: Submit deterministic unlink operation
    R->>F: Close gate, unlink exact installation generation
    R->>C: Persist revoked binding
    R->>F: Complete gate per eligibility
    R->>C: Persist terminal outcome
    C-->>UI: COMPLETED operation
    A->>F: Old session rejected
    A->>I: Old export rejected
    UI->>C: Request new invitation
    A->>F: Re-enroll same installation with new credentials
    F->>R: New enrollment event
    R->>C: New active binding; old remains revoked
```

The diagram summarizes externally observed behavior and ownership; it is not an exact journal instruction sequence. Invitation creation and business synchronization are separate from the technical exchange. An installation survives restart and authorized re-enrollment. Unlink targets the exact binding generation and never deletes native installation identity. Retry/replay must not create duplicate business effects. Maintenance closes enrollment eligibility while an existing binding can continue; unknown lifecycle outcomes fail closed. Enter/exit maintenance are application-level operations in this baseline, not exposed public HTTP commands.

## Public integration surface

Base: Core `/api/v1/fleet`; use authenticated IAM principals and applicable permissions (`agent:manage` for management). Wire source: Core `api/v1/agent-enrollment.yaml` and `api/v1/asset-topology.yaml`.

| Method | Path relative to base | Purpose |
|---|---|---|
| POST | `/invitations` | Create invitation for `node_id`, with `Idempotency-Key` |
| GET | `/invitations/{invitationId}` | Read invitation |
| GET | `/installations` | List installations |
| GET | `/installations/{installationId}` | Read installation and business context |
| GET | `/bindings` | List bindings |
| GET | `/bindings/{bindingId}` | Read exact binding generation |
| POST | `/bindings/{bindingId}/unlink` | Submit or return existing operation, HTTP 202 |
| GET | `/operations/{operationId}` | Poll operation; do not equate ACCEPTED with completion |

For unlink, `COMPLETED` is success; `REJECTED` and `REQUIRES_ATTENTION` need investigation. A lost mutation response is not permission to submit with new identity. Retain the original request key and operation/binding IDs. The normal runtime officially enables `FLEET_UNLINK_API_ENABLED=true`; retain the configuration guard for signed Restate and authenticated submission. Core defaults may remain fail-closed outside the approved deployment profile.

## Deployment and trust

| Local endpoint | Purpose |
|---|---|
| `http://127.0.0.1:18080/api/v1` | Core API |
| `https://127.0.0.1:28081` | Fleet agent enrollment |
| `wss://127.0.0.1:28082/v1/opamp` | Supervisor control |
| `https://127.0.0.1:14319/v1/metrics` | OTLP HTTP JSON ingestion |
| `http://127.0.0.1:14133` | Gateway health |
| `http://127.0.0.1:13000` | Grafana |
| `http://127.0.0.1:9070` | Restate Admin, local only |

Normal project `ar-imms` uses the bootstrap overlay; `ar-imms-durability` is a separate test project with fault hooks and distinct state. No fault overlay or test caller belongs in the normal or VPS deployment. Prometheus is internal; Grafana proxies queries. The three-CA profile separates Fleet server trust, ingress server trust and internal client trust. Native Agent receives only public Fleet/ingress CA certificates and its own issued credentials. Core/Fleet service secrets and CA private keys remain in protected ignored files. Keep MongoDB and Restate state together; never delete volumes or regenerate keys during ordinary bootstrap/recovery.

## Acceptance ledger (manual and distributed evidence)

| Gate | Observed result |
|---|---|
| E02 normal bootstrap | PASS; readiness and registered definitions, authenticated frontend reads; fresh local database deployment also verified |
| FM11-B P0 | PASS; D04/D02 real API regression, TA5 Core outage and dispatcher crash, TA6 Mongo transaction rollback/lost result, TA7 four unlink crash boundaries, TA8 maintenance and gate fencing, terminal outcome checks within batch |
| D03 Windows install/enroll | PASS; fresh service awaited enrollment; invitation exchange created one active binding |
| D03 Supervisor / Collector | PASS; OpAMP connected, Collector ready, generations 1/1/1 |
| D03 metrics | PASS; 1,617 received/exported points and Grafana host-metric queries |
| D03 restart | PASS; Agent/host IDs and binding preserved; OpAMP reconnect; sent points 441 to 1,470 and later 2,646 |
| D03 unlink | PASS; operation COMPLETED, binding/installation revoked, live OpAMP session rejected and closed |
| D03 telemetry interruption | Observed; sent counter fixed at 6,762, failures rose 1,176 to 2,793 |
| D03 re-enrollment | PASS; same Agent and Node, new credential ID and active binding, old binding revoked; Collector ready, 882 sent points |
| Official unlink configuration | PASS; normal runtime flag true, readiness and authenticated read smoke after Core rebuild |

The Windows evidence above is operator-provided runtime output, not a new run performed by this document. Counts are cumulative Collector metric points, not distinct metrics. The automation candidate is a separate patch; it must pass on the actual Windows host before claiming automated D03 acceptance. Do not commit bearer tokens or raw auth responses with evidence.

## Deferred evidence and release boundaries

- Native enter/exit maintenance deferred because no public creation endpoint exists; FM11-B application-boundary cases passed.
- Manual D03 did not record exact OTLP HTTP rejection status, old credential replay after re-enrollment, direct Prometheus Agent label verification, or Supervisor instance UID continuity. The automation candidate adds stricter OTLP and attribution checks; these are pending a real run.
- Restate pause visibility and real journal expiration deferred; retention is not claimed verified.
- Agent doctor does not yet expose complete delivery/control-plane evidence. Startup TLS/OpAMP warnings and Mongoose deprecation are recorded follow-up items, not silently fixed.
- Latest Linux native full-stack run, browser CORS compatibility after the Core change, and actual VPS exposure/security checks are pending. Previous Linux UAT is not a substitute for this release gate.
- No claim that AR/MR, AI RCA, alert or ticket features are accepted by these integration tests.

## Source and operational references

- [Local deployment runbook](LOCAL-DEPLOYMENT.md), [FM11-B isolated runbook](tests/durability/FM11-B.md).
- Core: `docs/local/architecture/agent-management/fm11b-business-durability.md`; `test/integration/fleet-durability/`.
- Shared: `business/02-agent-lifecycle-durability.md` and published API contracts; use the pinned shared revision.
- Agent: `docs/local/verification/secure-otlp-supervisor-uat.md`, `cmd/agentctl/`, `configs/fleet/otel.yaml`, `internal/otlp/ingress/handler.go`.
- Historical [PKI verification record](TEST-STATUS.md) is not the current system acceptance ledger.

VPS handoff must choose/pin actual source or image revisions, preserve secrets and backup state, establish correct external DNS/TLS, verify firewall and reverse proxy boundaries, apply migrations/seed, and repeat authenticated smoke plus native Agent E2E against an explicitly authorized test deployment. Do not expose Restate Admin/ingress, MongoDB or Fleet internal mTLS endpoints. Local loopback commands are not a production deployment recipe.
