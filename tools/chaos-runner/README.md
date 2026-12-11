# Chaos Runner (`tools/chaos-runner`)

Fault Injection & Chaos Engineering Harness for `ar-imms-infra`. Injects real OS kernel, Docker cgroup, disk, network (Toxiproxy / `tc netem`), and thermal faults into the live `edge-loadgen -> edge-gateway -> edge-worker` workload and emits `ground-truth.jsonl` + Grafana region annotations for Phase 3 Anomaly Detection and AI/RAG RCA evaluation.

## Quickstart (Single-Host Windows or Linux)

1. **Start the `edge-probe` workload with the chaos overlay:**

   ```powershell
   cd tools/edge-probe
   docker compose -f compose.edge-workload.yaml -f compose.chaos.yaml up -d --build
   ```

2. **Validate the inventory and all 7 scenarios (`SCN-00..06`):**

   ```powershell
   cd ../chaos-runner
   go run ./cmd/chaos-runner validate --inventory inventory.single-host.yaml --scenarios all
   ```

3. **Dry-run (zero target mutations):**

   ```powershell
   go run ./cmd/chaos-runner run --inventory inventory.single-host.yaml --scenarios all --mode fast-demo --dry-run
   ```

4. **Run the fast-demo suite (with optional Grafana annotations & Prometheus sensor checks):**

   ```powershell
   go run ./cmd/chaos-runner run `
     --inventory inventory.single-host.yaml `
     --scenarios all `
     --mode fast-demo `
     --seed 42 `
     --grafana-url http://127.0.0.1:13000 `
     --grafana-token "admin:<password>"
   ```

## Scaling to Multi-Host Clusters

Copy `inventory.cluster.example.yaml`, configure SSH hosts (`known_hosts` is strictly required), install the compiled `chaos-runner` binary at `agent.path` on each remote host, and run with `--inventory your-cluster.yaml`. Scenarios require zero changes—label selectors fan out automatically across all matching nodes.

## CLI Reference

| Command | Purpose |
|---|---|
| `run` | Execute scenarios (`--mode full\|fast-demo`, `--scenarios all\|SCN-02,SCN-04`, `--repeat N`, `--seed S`, `--shuffle`, `--dry-run`, `--no-auto-recover`) |
| `plan` | Alias for `run --dry-run` |
| `recover` | Replay `Revert` for any pending handles left in `.chaos/state/wal.jsonl` |
| `validate` | Validate inventory, health profiles, scenarios, and selector resolution |
| `inventory resolve` | Inspect resolved `TargetRef`s for a `--kind` and `--selector` |
| `stress cpu\|thermal` | Target-side bounded stress kernel (`--ttl` required, max `30m`) |
| `reaper` | Target-side dead-man lease reaper (`--lease <file>`) |

## Outputs & Safety Guarantees

- **Run artifacts:** `runs/<run_id>/{run.json, ground-truth.jsonl, events.jsonl}`.
- **Crash recovery:** Every fault snapshots original container/service baselines before `Inject`, writes an `fsync`'d WAL entry, and arms a detached dead-man reaper (or native TTL). On startup, `run` reconciles any dangling WAL handles automatically unless `--no-auto-recover` is set.
- **Steady-State Health Gate:** Verifies container health, restart stability, `/api/ping` latency/error budget, clean Toxiproxy toxics, idle worker hooks, empty leases, and optional thermal cooldown before and after each experiment.

## Full Verification Guide

See [CHAOS-RUNNER-VERIFICATION-GUIDE.md](../../docs/CHAOS-RUNNER-VERIFICATION-GUIDE.md) for the complete step-by-step runbook covering automated `-race` tests, crash-recovery verification, Grafana annotation checks, and `telemetry-agent` correlation.
