# Chaos Runner: Run & Verification Guide

End-to-end guide for validating, running, and verifying the **Fault Injection & Chaos Engineering Harness** (`tools/chaos-runner` + `tools/edge-probe` chaos overlay) on a single Windows/Linux host or multi-host cluster.

For architecture, interfaces, and schemas, see [CHAOS-HARNESS-DESIGN.md](./CHAOS-HARNESS-DESIGN.md).

---

## Prerequisites

- **Go 1.26+** (`go version`)
- **Docker Desktop / Docker Engine** with Docker Compose v2 (`docker compose version`)
- *(Optional, for visual correlation & thermal verification)* Local observability stack running:
  - **Grafana:** `http://127.0.0.1:13000` (check `deploy/.env` for `GRAFANA_ADMIN_USER` / `GRAFANA_ADMIN_PASSWORD`)
  - **Prometheus:** `http://127.0.0.1:9090` (or exposed host port)
  - **Telemetry Agent (`agentctl`):** installed and enrolled on the host so the OTel Collector receives OTLP HTTP spans (`127.0.0.1:4318`) and tails workload logs.

---

## Step 1: Automated Quality & Race Gate

Run formatting, static analysis, compilation, native tests, and Linux race-detector tests (via `golang:1.26.11` Docker container) for both modules:

```powershell
# 1. Edge Probe workload
cd tools/edge-probe
gofmt -l cmd/edge-gateway cmd/edge-loadgen cmd/edge-worker internal/loadgen internal/pool internal/chaoshooks
go vet ./cmd/... ./internal/loadgen ./internal/pool ./internal/chaoshooks
go build ./...
go test -count=1 ./...
docker run --rm -v "${PWD}:/src" -v arimms-gomodcache:/go/pkg/mod -w /src golang:1.26.11 go test -race -count=1 ./...

# 2. Chaos Runner harness
cd ../chaos-runner
gofmt -l .
go vet ./...
go build ./...
go test -count=1 ./...
docker run --rm -v "${PWD}:/src" -v arimms-gomodcache:/go/pkg/mod -w /src golang:1.26.11 go test -race -count=1 ./...
```

Or from the repository root (on Linux/WSL/Git Bash with `make`):

```bash
make chaos-test
make chaos-test-race
```

**Expected:** Every package passes with exit code `0`, zero `gofmt -l` output, and zero data races.

---

## Step 2: Launch `edge-probe` with the Chaos Overlay

Layer `compose.chaos.yaml` on top of `compose.edge-workload.yaml` to enable Toxiproxy, loopback-only control ports, bounded gateway pooling, CPU work, and `ENABLE_CHAOS_HOOKS=true`:

```powershell
cd tools/edge-probe
docker compose -f compose.edge-workload.yaml -f compose.chaos.yaml up -d --build
docker compose -f compose.edge-workload.yaml -f compose.chaos.yaml ps
```

Verify all 4 loopback endpoints respond `200 OK`:

```powershell
curl.exe -fsS http://127.0.0.1:18085/healthz       # -> ok
curl.exe -fsS http://127.0.0.1:18085/api/ping      # -> {"ok":true}
curl.exe -fsS http://127.0.0.1:19091/chaos/state   # -> all hooks inactive
curl.exe -fsS http://127.0.0.1:18090/healthz       # -> ok
curl.exe -fsS http://127.0.0.1:18474/proxies       # -> {"edge-worker":{...,"toxics":[]}}
```

*(Note: On Linux hosts using `/var/log/arimms-demo`, set `EDGE_LOG_DIR=/var/log/arimms-demo` before `docker compose up`. By default `compose.chaos.yaml` writes logs to `/tmp/arimms-demo` inside the containers so non-root `USER probe` works out of the box on Windows Docker Desktop.)*

---

## Step 3: Validate Inventory, Scenarios & Dry-Run

Build `chaos-runner` and verify selector resolution and planned commands without mutating any containers:

```powershell
cd tools/chaos-runner
go build -o chaos-runner.exe ./cmd/chaos-runner

# 1. Validate inventory + all 7 scenarios (8 expanded instances: SCN-01 has 2 variants)
.\chaos-runner.exe validate --inventory inventory.single-host.yaml --scenarios all

# 2. Dry-run (--dry-run / plan): prints resolved targets and planned commands
.\chaos-runner.exe run --inventory inventory.single-host.yaml --scenarios all --mode fast-demo --dry-run

# 3. Confirm edge-worker baseline is untouched (Memory=100663296, NanoCpus=0, CpuQuota=0)
docker inspect ar-imms-edge-probe-edge-worker-1 --format '{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.CpuQuota}}'
```

---

## Step 4: Verify Crash-Safety & WAL Recovery (`recover`)

Verify that killing `chaos-runner` mid-fault leaves a recoverable WAL entry and restores baseline limits:

```powershell
# Terminal 1: start SCN-02 (fast-demo)
.\chaos-runner.exe run --inventory inventory.single-host.yaml --scenarios SCN-02 --mode fast-demo
```

Once the log prints `injected fault=mem-cap type=container_memory_limit` (after the ~60s baseline):

```powershell
# Confirm worker is capped to 64 MiB (67108864 bytes)
docker inspect ar-imms-edge-probe-edge-worker-1 --format '{{.HostConfig.Memory}}'

# Force-kill chaos-runner.exe (find PID via Task Manager or Get-Process chaos-runner)
taskkill /F /IM chaos-runner.exe

# Inspect pending WAL handles, then recover
Get-Content .chaos/state/wal.jsonl
.\chaos-runner.exe recover --inventory inventory.single-host.yaml

# Confirm 96 MiB (100663296) is restored and hooks are inactive
docker inspect ar-imms-edge-probe-edge-worker-1 --format '{{.HostConfig.Memory}}'
curl.exe -fsS http://127.0.0.1:19091/chaos/state
```

---

## Step 5: Run Full Scenario Suites (`fast-demo` & `full`)

### Fast Demo (~28–30 min, 8 experiments)

Timeline per experiment: `60s` baseline / `90s` fault / `60s` recovery.

```powershell
.\chaos-runner.exe run `
  --inventory inventory.single-host.yaml `
  --scenarios all `
  --mode fast-demo `
  --seed 42 `
  --grafana-url http://127.0.0.1:13000 `
  --grafana-token "admin:<GRAFANA_ADMIN_PASSWORD>"
```

*(Pass `--shuffle` to randomize execution order deterministically with `--seed`, `--repeat N` for multiple epochs, `--scenarios SCN-02,SCN-04` to run a subset, or `--prometheus-url <URL>` to enable Prometheus thermal sensor delta verification in `SCN-05`.)*

### Full Dataset Generation (~2.5 hours, 8 experiments)

Timeline per experiment: `10m` baseline / `6m` fault / `5m` recovery.

```powershell
.\chaos-runner.exe run `
  --inventory inventory.single-host.yaml `
  --scenarios all `
  --mode full `
  --seed 42 `
  --grafana-url http://127.0.0.1:13000 `
  --grafana-token "admin:<GRAFANA_ADMIN_PASSWORD>"
```

---

## Step 6: Verify Outputs, Telemetry & Grafana Correlation

### 1. Ground-Truth JSONL & Run Artifacts

Inspect `runs/<run_id>/`:
- `run.json` — run manifest (`run_id`, `seed`, `planned_order`, `inventory_sha256`).
- `events.jsonl` — live lifecycle events (`experiment_started`, `fault_injected`, `fault_reverted`, `experiment_finished`).
- `ground-truth.jsonl` — one JSON record per experiment:

```powershell
$run = Get-ChildItem runs | Sort-Object LastWriteTime -Descending | Select-Object -First 1
Get-Content "$($run.FullName)\ground-truth.jsonl" | ForEach-Object {
  $o = $_ | ConvertFrom-Json
  [PSCustomObject]@{
    experiment = $o.experiment_id
    status     = $o.status
    fault_type = $o.fault_type
    requested  = $o.requested_at
    injected   = $o.injected_at
    verified   = $o.effect_verified_at
    reverted   = $o.reverted_at
    side_fx    = $o.side_effects.Count
  }
} | Format-Table -AutoSize
```

**Expected checks across all 8 lines:**
- `status` is `completed` across `SCN-00`, `SCN-01` (`container-throttle` & `host-contention`), `SCN-02` (`oom_events` or `exit_137_events` / `restart_count_delta >= 1`), `SCN-03` (`side_effects` includes the 8 MiB tmpfs memory footprint), `SCN-04`, `SCN-05`, and `SCN-06`.
- Timestamps satisfy `requested_at <= injected_at <= effect_verified_at <= reverted_at`.
- No secrets appear in `commands_executed`.
- Post-run steady state is clean (`CpuQuota: -1`, `Memory: 100663296`, empty Toxiproxy toxics, idle `/chaos/state`).

### 2. Grafana Region Annotations & Dashboards

Confirm chaos region annotations were posted (`time` and `timeEnd` populated):

```powershell
curl.exe -sS -u "admin:<GRAFANA_ADMIN_PASSWORD>" "http://127.0.0.1:13000/api/annotations?tags=chaos&limit=20"
```

To overlay the shaded fault windows on any chart in `http://127.0.0.1:13000` (**Dashboards → AR-IMMS Observability**):
1. Open **Dashboard settings → Annotations → Add annotation query**.
2. Set Data source to **`-- Grafana --`**, Filter by **`Tags`**, and enter `chaos`.
3. Save and set the time picker to cover your experiment window.

### 3. Correlating with Enrolled `telemetry-agent`

When your host `telemetry-agent` (`agentctl status` healthy) is enrolled and forwarding OTLP + host/container metrics:
- **SCN-01 / SCN-05:** Open **01 - Fleet & Host Infrastructure** to inspect CPU load, `iowait`, package temperatures, fan RPM, and clock throttling aligned with the fault annotations.
- **SCN-01a / SCN-02 / SCN-03:** Open **02 - Container & Docker Workload Telemetry** to inspect `edge-worker` CPU throttling, memory RSS + OOM restart spikes, and container I/O.
- **SCN-04 / SCN-06:** Open **03 - Distributed Traces & Service RED** to inspect elevated `edge-worker` span latency, gateway connection retries, and cascading `503` pool-exhaustion spans on `/api/ping` correlated to logs in Loki.

---

## Step 7: Multi-Host Cluster Runs & Cleanup

- **Multi-Host Cluster:** Copy `tools/chaos-runner/inventory.cluster.example.yaml`, configure SSH targets (`known_hosts` is strictly enforced), deploy the compiled `chaos-runner` binary to `agent.path` on each remote host, and run with `--inventory your-cluster.yaml`. Scenarios require no modifications.
- **Teardown on single host:**

```powershell
cd tools/edge-probe
docker compose -f compose.edge-workload.yaml -f compose.chaos.yaml down
```
