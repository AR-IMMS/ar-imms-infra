# Fault Injection & Chaos Engineering Harness: Design

Repo: `ar-imms-infra` · Module: `tools/chaos-runner` (Go 1.26) · Workload: `tools/edge-probe` · Branch: `feat/chaos-runner`

## Goal

Run the real `edge-loadgen → edge-gateway → edge-worker` workload, inject **real** kernel, Docker, network, and thermal faults, and let the OS kernel, container runtime, hardware sensors, and applications react naturally. Each fault is paired with an exact ground-truth record (`ground-truth.jsonl`) and a Grafana region annotation so Phase 3 Anomaly Detection and AI/RAG RCA models train and evaluate on authentic multi-signal telemetry (Metrics + Logs + Traces).

---

## Core Design Principles

1. **One binary, three roles.** `chaos-runner` is the controller. It also acts as the target-side **agent** (`chaos-runner stress …`, `chaos-runner reaper …`). Host-level faults (CPU, thermal) are built-in Go stress kernels with a hard `--ttl`, so they behave identically on Windows and Linux with no `stress-ng` dependency. On multi-host setups, the binary lives on each target at `agent.path`, configured in inventory.
2. **Docker via CLI over Exec.** Docker is driven through the `docker` CLI, run by a host's `Exec` driver (`local` or `ssh`), rather than the Docker Go SDK. Toxiproxy, Grafana, and `edge-probe` hooks use plain HTTP. Third-party dependencies stay minimal (`gopkg.in/yaml.v3`, `golang.org/x/crypto/ssh`).
3. **Remote services stay bound to `127.0.0.1`.** For remote hosts, the HTTP driver dials endpoints through that host's SSH connection (`ssh.Client.Dial`), so hooks and Toxiproxy are never exposed over the network and no SSH tunnels are needed.
4. **Base compose stays untouched.** All chaos wiring lives in an overlay (`tools/edge-probe/compose.chaos.yaml`): Toxiproxy, `ENABLE_CHAOS_HOOKS=true`, loopback-only published ports (`18080`, `18090`, `19091`, `18474`), and sandbox mounts. All new `edge-probe` options default to legacy behavior when the overlay is not used.
5. **SCN-04 packet loss semantics.** Toxiproxy operates at L4 (TCP) and cannot drop individual packets. In the default Toxiproxy backend, "15% packet loss" is modeled as `latency` (`200 ms ± 50 ms`) plus a `reset_peer` toxic with `toxicity: 0.15`, paired with bounded connection-error retries in `edge-gateway` (`EDGE_WORKER_RETRIES=2`) so RPC spans record authentic retries. True packet-level loss is available via the optional Linux `netem` backend (`tc` scoped to the worker container veth/port).
6. **Single-host Windows vs. WSL2 container boundary.** On Docker Desktop for Windows, containers run inside the WSL2 VM, so container-scoped signals (cgroup throttling, OOMKill, blkio/iowait) appear in container and VM telemetry. Host-level faults (`SCN-01b`, `SCN-05`) run natively on Windows and compete with the VM's vCPUs.
7. **SCN-02 OOM verification on Docker Desktop WSL2.** `docker events` does not reliably emit an explicit `oom` event on every Docker Engine / WSL2 kernel version and may only emit `die` with `exitCode=137` alongside a `RestartCount` increment. `Verify` accepts **either** an `oom` event **or** container exit with `exitCode == 137` / increased `RestartCount`.
8. **SCN-03 two-phase disk & storage full.** Docker Desktop named volumes sit on a large ext4 disk that won't naturally fill. `SCN-03` runs two real sub-phases: (a) `fsync`-heavy writes on the named sandbox volume (`edge-chaos-sandbox`) causing real `iowait` and `/work` journal stalls, followed by (b) filling an `8 MiB` size-capped `tmpfs` (`/sandbox/quota`) until the kernel returns a real `ENOSPC` error on `/work` quota WAL writes. The ~8 MiB tmpfs memory footprint against the worker's cgroup is recorded in `side_effects`.

---

## Architecture

```mermaid
flowchart LR
  subgraph CLI["chaos-runner (controller)"]
    CMD["run / recover / validate / plan"] --> ENG["Engine (state machine)"]
    ENG --> SCH["Scheduler: seed, shuffle, repeat"]
    ENG --> GATE["Steady-State Health Gate"]
    ENG --> REG["Fault Registry"]
    ENG --> JRN["Journal (WAL, fsync)"]
    ENG --> REC["Recorder fan-out"]
    REC --> GT["ground-truth.jsonl / events.jsonl"]
    REC --> GRAF["Grafana annotations"]
    INV["Inventory + Selector"] --> ENG
    SCN["Scenarios YAML"] --> ENG
  end
  REG --> F1["Faults: container_cpu_throttle, container_memory_limit, worker_memory_leak, worker_latency, disk_pressure, network_degradation, host_cpu_stress, host_thermal_load, load_profile"]
  F1 --> DRV["Drivers: local, ssh (exec), docker (over exec), http (direct or ssh-dialed)"]
  DRV --> T1["Docker Engine: docker update / inspect / events"]
  DRV --> T2["edge-worker chaos hooks :19091"]
  DRV --> T3["Toxiproxy API :18474"]
  DRV --> T4["edge-loadgen control :18090"]
  DRV --> T5["chaos-runner stress / reaper (detached, TTL)"]
```

### Experiment Lifecycle State Machine

```mermaid
stateDiagram-v2
  [*] --> Reconcile: auto-recover pending WAL
  Reconcile --> PreGate
  PreGate --> Baseline: healthy
  PreGate --> Skipped: gate timeout
  Baseline --> Capture: snapshot originals (read-only)
  Capture --> Journaled: WAL begin (fsync) + arm reaper
  Journaled --> Injecting
  Injecting --> Verifying: injected_at
  Injecting --> Reverting: error (partial)
  Verifying --> Holding: effect_verified_at
  Verifying --> Holding: verify timeout (effect_not_verified)
  Holding --> Reverting: fault window over / SIGINT
  Reverting --> Recovery: reverted_at, WAL end, disarm reaper
  Recovery --> PostGate
  PostGate --> Done
  PostGate --> Contaminated: gate timeout (next run reconciles first)
```

The orchestration engine never switches on scenario ID. It resolves each `faults[].type` through the fault registry and executes the generic lifecycle.

---

## Inventory & Selector Model

Node kinds: `host`, `container` (runs on a host, resolved via Compose project/service labels), and `service` (infrastructure helpers such as Toxiproxy). Every node has `labels` (key-value map) and `tags`. `os: auto` resolves to `runtime.GOOS` for `local` or `uname -s` over SSH.

### Single-Host Inventory (`inventory.single-host.yaml`)

```yaml
apiVersion: chaos.ar-imms/v1
kind: Inventory
metadata: { name: single-host }
state_dir: .chaos/state
hosts:
  - name: local
    connection: { driver: local }
    agent: { path: "" }                  # "" = current binary
    labels: { role: host, os: auto, tags: [physical, thermal-capable] }
    telemetry: { prometheus_host_label: "" }
containers:
  - name: edge-worker
    host: local
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-worker }
    labels: { role: worker, app: edge-probe }
    endpoints: { chaos: http://127.0.0.1:19091 }
    network: { proxy: toxiproxy, proxy_name: edge-worker }
  - name: edge-gateway
    host: local
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-gateway }
    labels: { role: gateway, app: edge-probe }
    endpoints: { health: http://127.0.0.1:18080/healthz, ping: http://127.0.0.1:18080/api/ping }
  - name: edge-loadgen
    host: local
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-loadgen }
    labels: { role: loadgen, app: edge-probe }
    endpoints: { control: http://127.0.0.1:18090 }
services:
  - name: toxiproxy
    host: local
    labels: { role: netproxy }
    endpoints: { api: http://127.0.0.1:18474 }
```

### Multi-Host Cluster Inventory (`inventory.cluster.example.yaml`)

```yaml
apiVersion: chaos.ar-imms/v1
kind: Inventory
metadata: { name: dc-cluster }
hosts:
  - name: win-ws01
    connection: { driver: local }
    labels: { role: host, os: windows, tags: [physical, thermal-capable] }
  - name: ubuntu-vm
    connection:
      driver: ssh
      address: 10.0.0.21:22
      user: arimms
      identity_file: ~/.ssh/id_ed25519
      known_hosts: ~/.ssh/known_hosts
    agent: { path: /usr/local/bin/chaos-runner }
    labels: { role: host, os: linux, tags: [vm, edge] }
  - name: dc-node-02
    connection: { driver: ssh, address: 10.0.0.22:22, user: arimms, identity_file: ~/.ssh/id_ed25519, known_hosts: ~/.ssh/known_hosts }
    agent: { path: /usr/local/bin/chaos-runner }
    labels: { role: host, os: linux, tags: [physical, thermal-capable] }
containers:
  - { name: worker-vm,  host: ubuntu-vm,  resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-worker },
      labels: { role: worker, app: edge-probe }, endpoints: { chaos: http://127.0.0.1:19091 },
      network: { proxy: toxiproxy-vm, proxy_name: edge-worker } }
  - { name: worker-n02, host: dc-node-02, resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-worker },
      labels: { role: worker, app: edge-probe }, endpoints: { chaos: http://127.0.0.1:19091 },
      network: { proxy: toxiproxy-n02, proxy_name: edge-worker } }
services:
  - { name: toxiproxy-vm,  host: ubuntu-vm,  labels: { role: netproxy }, endpoints: { api: http://127.0.0.1:18474 } }
  - { name: toxiproxy-n02, host: dc-node-02, labels: { role: netproxy }, endpoints: { api: http://127.0.0.1:18474 } }
```

### Selector Semantics

```yaml
target:
  kind: container            # host | container | service
  match_labels: { role: worker }
  match_expressions:         # In | NotIn | Exists | DoesNotExist | Contains (tags)
    - { key: tags, operator: Contains, values: [thermal-capable] }
  pick: all                  # all (fan-out) | one | random:<n> | percent:<p>
  min_matches: 1
```

On single-host, `role: worker` resolves to 1 container (`1` handle). On a cluster, it fans out to all matching containers in parallel while sharing one ground-truth record with `target_hosts` listing all affected hosts.

---

## Core Interfaces (`tools/chaos-runner/internal/...`)

```go
// fault/fault.go
type Fault interface {
    Type() string
    Validate(p Params, t Target) error
    Plan(t Target, p Params) ([]PlannedAction, error) // no side effects (--dry-run)
    Capture(ctx context.Context, env Env, h *Handle) error // read-only: snapshot originals into h.State
    Inject(ctx context.Context, env Env, h *Handle) error
    Verify(ctx context.Context, env Env, h *Handle) (Evidence, error) // ErrNotYet until observable
    Revert(ctx context.Context, env Env, h *Handle) error             // idempotent; safe after partial Inject
    TTL(h *Handle) TTLSpec                                            // native or target-side reaper actions
}

type Handle struct {
    ID, RunID, ExperimentID, FaultID, FaultType string
    Target    TargetRef
    Params    Params
    State     json.RawMessage
    Phase     HandlePhase // planned|captured|injecting|injected|reverting|reverted
    Deadline  time.Time
    CreatedAt time.Time
}

type TTLSpec struct {
    Native bool
    Reaper []ReaperAction
}

type Exec interface {
    Run(ctx context.Context, c Command) (Result, error)
    Spawn(ctx context.Context, c Command) (pid string, err error)
    OS() string
}

type Docker interface {
    Resolve(ctx context.Context, sel ResolveSpec) (ContainerID string, err error)
    Inspect(ctx context.Context, id string) (ContainerInfo, error)
    Update(ctx context.Context, id string, r Resources) error
    Events(ctx context.Context, id string, since, until time.Time, kinds ...string) ([]Event, error)
    ExecIn(ctx context.Context, id string, argv ...string) (Result, error)
}

type HTTP interface {
    Do(ctx context.Context, host string, req *http.Request) (*http.Response, error)
}

type Env interface {
    Exec(host string) Exec
    Docker(host string) Docker
    HTTP() HTTP
    Inventory() *inventory.Inventory
    Clock() clock.Clock
}

type Journal interface {
    Begin(h Handle) error
    Update(h Handle) error
    End(id string, outcome Outcome) error
    Pending() ([]Handle, error)
    Compact() error
    Close() error
}

type Recorder interface {
    ExperimentStarted(ctx context.Context, r *Record) error
    FaultInjected(ctx context.Context, r *Record, f *FaultRecord) error
    FaultReverted(ctx context.Context, r *Record, f *FaultRecord) error
    ExperimentFinished(ctx context.Context, r *Record) error
    Close() error
}

type Clock interface {
    Now() time.Time
    After(d time.Duration) <-chan time.Time
    NewTicker(d time.Duration) Ticker
}
```

### Crash-Safety Ordering

For each handle: `Capture` (read-only) → `Journal.Begin` (fsync, includes originals) → arm reaper (if `!TTL.Native`) → `Inject` → `Journal.Update(injected)` → … → `Revert` → `Journal.End` → disarm reaper (remove lease file).
- A single-runner lock file prevents concurrent runs against the same `state_dir`.
- `chaos-runner recover` (and automatic pre-run reconciliation) replays `Revert` for every `Pending()` handle and records `status: reverted_by_recover`.
- Detached target-side `chaos-runner reaper` processes fire at `Deadline` if the controller crashes or disconnects.

---

## Fault Catalogue

| Fault type | Mechanism | Capture → Revert | TTL | Verify |
|---|---|---|---|---|
| `container_cpu_throttle` | `docker update --cpus <n>` | `NanoCpus/CpuQuota/CpuPeriod/CpusetCpus` restored | reaper | `cpu.stat nr_throttled` delta > 0 |
| `container_memory_limit` | `docker update --memory X --memory-swap X` | `Memory/MemorySwap/MemoryReservation` restored | reaper | `docker inspect` shows new limit |
| `worker_memory_leak` | hook `POST /chaos/memory-leak {rate_mib_s, persist, ttl}` | `DELETE` hook + delete persist file | native | `oom` event OR `die` (`exitCode=137`) / `RestartCount` delta |
| `worker_latency` | hook `POST /chaos/latency {delay_ms, jitter_ms, ttl}` | `DELETE` hook | native | hook `GET /chaos/state` + gateway ping p95 |
| `disk_pressure` | hook `POST /chaos/disk {phase: io\|fill, write_mib_s, fsync, ttl}` | `DELETE` hook → stop + unlink sandbox files | native | hook stats (`fsync_p99_ms`, `bytes_written`, `enospc_errors`) |
| `network_degradation` | Toxiproxy toxics (`latency`, `reset_peer`); optional Linux `netem` | delete toxics by name / `tc qdisc del` | reaper | `GET /proxies/<name>/toxics` matches |
| `host_cpu_stress` | `chaos-runner stress cpu --threads N --duty 0.9 --ttl` | kill PID | native | agent PID alive + host CPU sample |
| `host_thermal_load` | `chaos-runner stress thermal --threads all --ttl` | kill PID | native | Prometheus max temp rises ≥ ΔT (falls back to agent-alive if unconfigured) |
| `load_profile` | `PUT :18090/control/profile {…, ttl}` on `role: loadgen` | `PUT` previous profile | native | `GET /control/profile` echo |

---

## Scenario Suite & Timelines

- **`full` mode:** `baseline: 10m`, `fault: 6m`, `recovery: 5m` (~21 min per scenario/variant).
- **`fast-demo` mode:** `baseline: 60s`, `fault: 90s`, `recovery: 60s` (~3.5 min per scenario/variant).

| ID | Faults (`start_after` offsets) | Fault-Phase Load |
|---|---|---|
| **SCN-00** | none | gentle sine baseline (`base_rps: 4, amplitude_rps: 2`) |
| **SCN-01a** | `container_cpu_throttle {cpus: 0.15}` on `role: worker` | moderate (`10 rps`) |
| **SCN-01b** | `host_cpu_stress {threads: auto-2, duty: 0.9}` on `role: host` | moderate (`10 rps`) |
| **SCN-02** | `container_memory_limit {memory: 64m}` → `worker_memory_leak {rate_mib_s: 2, persist: true}` | baseline |
| **SCN-03** | `disk_pressure {phase: io, write_mib_s: 64, fsync: true}` → after 50% window `disk_pressure {phase: fill}` | baseline |
| **SCN-04** | `network_degradation {latency_ms: 200, jitter_ms: 50, reset_toxicity: 0.15}` | baseline |
| **SCN-05** | `host_thermal_load {threads: all}` on `tags Contains thermal-capable` | baseline (+ temp cooldown gate) |
| **SCN-06** | `worker_latency {delay_ms: 1500, jitter_ms: 200}` on `role: worker` | spike (`40 rps, concurrency: 32`) |

### Steady-State Health Gate (`health/profiles.yaml`)
Every check passes `consecutive: 3` times in a row (every `5s`, timeout `3m` in `full` / `90s` in `fast-demo`):
- All `app: edge-probe` containers are running, Docker health is `healthy`, and `RestartCount` is stable across consecutive checks.
- `edge-gateway` `/healthz` returns `200`; `/api/ping` over 10 samples has `p95 < 300ms` and `< 5%` errors.
- Toxiproxy has zero active toxics; worker `GET /chaos/state` has no active faults; no live reaper lease files remain.
- Optional Prometheus checks when `--prometheus-url` is provided (e.g., SCN-05 temperature within `baseline + 3°C`).

---

## `ground-truth.jsonl` & Grafana Output Contracts

One JSON line per experiment in `runs/<run_id>/ground-truth.jsonl` (lifecycle events go to `events.jsonl`; run metadata goes to `run.json`):

```json
{
  "schema_version": "1.0",
  "run_id": "run-20261211T092210Z-7f3a",
  "experiment_id": "run-20261211T092210Z-7f3a/SCN-02/default/r0",
  "scenario_id": "SCN-02", "variant": "default", "repeat_index": 0,
  "mode": "full", "seed": 42, "inventory": "single-host", "inventory_sha256": "…",
  "fault_type": "worker_memory_leak",
  "faults": [
    {
      "fault_id": "leak", "fault_type": "worker_memory_leak",
      "target_hosts": ["local"],
      "targets": [{ "kind": "container", "name": "edge-worker", "host": "local", "container_id": "…", "labels": {"role": "worker"} }],
      "parameters": { "rate_mib_s": 2, "persist": true },
      "requested_at": "…", "injected_at": "…", "effect_verified_at": "…", "reverted_at": "…",
      "evidence": { "oom_events": 1, "exit_137_events": 1, "restart_count_delta": 1 },
      "status": "completed"
    }
  ],
  "target_hosts": ["local"],
  "requested_at": "…", "injected_at": "…", "effect_verified_at": "…", "reverted_at": "…",
  "phases": { "baseline": {"start": "…", "end": "…"}, "fault": {"start": "…", "end": "…"}, "recovery": {"start": "…", "end": "…"} },
  "root_cause_entity": { "kind": "container", "service": "edge-worker", "host": "local", "name": "edge-worker" },
  "affected_entities": [{ "kind": "container", "service": "edge-gateway", "host": "local" }],
  "expected_symptoms": ["worker_oomkilled", "worker_restart", "gateway_502_503_intermittent"],
  "remediable_by": ["raise_memory_limit", "fix_leak_and_redeploy", "restart_container"],
  "side_effects": [],
  "health_gate": { "pre": {"passed": true, "at": "…"}, "post": {"passed": true, "at": "…"} },
  "commands_executed": [
    { "at": "…", "phase": "capture", "driver": "docker", "host": "local", "argv": ["docker", "inspect", "…"], "exit_code": 0, "duration_ms": 41 }
  ],
  "status": "completed",
  "runner": { "version": "…", "git_sha": "…", "controller_host": "…", "os": "windows" }
}
```

- `status`: `completed | effect_not_verified | inject_failed | aborted | skipped_unhealthy | contaminated | reverted_by_recover | dry_run`.
- Sensitive headers, tokens, and key paths are redacted from `commands_executed`.
- **Grafana sink:** enabled when `--grafana-url` (`GRAFANA_URL`) and `GRAFANA_TOKEN` are set. Posts region annotations (`POST /api/annotations` on inject, `PATCH /api/annotations/{id}` with `timeEnd` on revert). Errors are logged and never fail the run.
