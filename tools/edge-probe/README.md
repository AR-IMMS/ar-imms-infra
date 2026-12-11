# Edge Probe Stack (Lightweight Verification Workload)

Minimal 3-container Go workload (~60-100 MiB total RAM) designed for modest physical hosts to verify Managed Logs, Distributed Traces, Checkpointing, and Outage Spooling end-to-end without heavy demo suites.

## Prerequisites on Physical Host

```bash
sudo mkdir -p /var/log/arimms-demo
sudo chmod 0755 /var/log/arimms-demo
```

Ensure the host `ar-imms-otelcol` binds `otlpreceiver` HTTP on `127.0.0.1:4318` (or Docker bridge IP when running containers) and `filelog` tails `/var/log/arimms-demo/*.log` (`0644`, readable by `arimms-agent` in group `adm`).

## Launch

```bash
docker compose -f compose.edge-workload.yaml up -d --build
```

## Chaos Engineering Overlay (`compose.chaos.yaml`)

For fault-injection runs with `tools/chaos-runner`, layer `compose.chaos.yaml` on top of the base compose file:

```bash
docker compose -f compose.edge-workload.yaml -f compose.chaos.yaml up -d --build
```

What the overlay enables (all control ports bound strictly to `127.0.0.1`):
- **`toxiproxy`** (`127.0.0.1:18474`): sits between `edge-gateway` and `edge-worker` (`toxiproxy:18081 -> edge-worker:8081`) so `SCN-04` network degradation affects only worker RPC traffic.
- **`edge-worker`** (`127.0.0.1:19091`): enables `ENABLE_CHAOS_HOOKS=true` on `:9091`, adds `5ms` CPU hashing work per `/work` call (`EDGE_WORKER_CPU_WORK_MS=5`), and mounts `/sandbox` (`edge-chaos-sandbox` volume) + `/sandbox/quota` (`8m` `tmpfs` for real `ENOSPC` in `SCN-03`).
- **`edge-gateway`** (`127.0.0.1:18085`): enables a bounded downstream pool (`EDGE_WORKER_POOL_SIZE=4`, `250ms` acquire timeout, `3s` worker timeout, `2` connection retries) and `/api/ping` for `SCN-06`.
- **`edge-loadgen`** (`127.0.0.1:18090`): enables dynamic load profile control via `GET/PUT/DELETE /control/profile`.

Without `compose.chaos.yaml`, `ENABLE_CHAOS_HOOKS` defaults to `false`, the worker chaos routes are disabled, and all services preserve their baseline behavior.

## 6-Step E2E Verification Checklist (Zero-Backdoor)

1. **Remote Rollout:** Create and assign a revision from `local-otlp-traces-logs` + `host-logs-linux-otlp` (or `host-logs-windows-otlp`) via `fleet-manager`; confirm `DESIRED -> EFFECTIVE`.
2. **Distributed Trace & Service Graph:** In Grafana -> Tempo, inspect 2-hop `edge-gateway -> edge-worker` traces and verify `agent_id`, `host.name`, `os.type`, Tempo Service Graph, and Prometheus `span-metrics`.
3. **2-Way Correlation:** From an error span (`?fail=true`) in Tempo, click **Logs for this span** to jump to the correlated `edge-worker` JSON log + stack trace in Loki, and jump back via `derivedFields` (`trace_id`).
4. **Reload Checkpointing:** Push a new revision (e.g., changing `batch.timeout`) while `edge-loadgen` runs; confirm `opampsupervisor` restarts Collector with zero duplicated and zero dropped log lines.
5. **Outage Spooling:** Stop `otlp-ingress` for 30s; confirm Collector RAM stays bounded under `memory_limiter` while spooling to `AR_IMMS_COLLECTOR_STORAGE_DIR`; restart `otlp-ingress` and verify buffered spans/logs drain to Tempo/Loki.
6. **Operations & Guardrails:** Run `CaptureSnapshot` (`logs` and `traces`) and `PreviewProcessor` via Fleet API; confirm `PathGuard` rejects `/etc/shadow` and `SecretGuard` rejects plaintext tokens.
