# D03 — Windows native end-to-end acceptance

Run against the normal local stack only. This is an acceptance runner for real
Core, Fleet, Restate, native Windows service, Supervisor, Collector and Prometheus.
It does not perform MongoDB or Restate resets, install mocks, or enable fault hooks.

## Preconditions

- Administrator PowerShell 7.4+, Python 3.10+, Go version required by the Agent,
  Git, local Docker Desktop; trusted sibling source checkouts.
- Agent supports explicit `enroll --invitation-stdin` (apply the matching Agent patch).
- Normal stack bootstrapped with `FLEET_UNLINK_API_ENABLED=true`, signed Restate and
  the default loopback port mapping. No concurrently running native Agent tests.
- Public CA PEMs under `generated/pki-three/ca/{fleet,ingress}/root.crt`.
- An existing normal Core administrator whose initial password has been changed.
- Dedicated local test host, not a production-managed installation.

Run from the Infra repository root after applying the matching Agent and Infra patches:

```powershell
python -m unittest discover -s tests/native-agent -v
.\scripts\bootstrap.ps1 --verify-only --frontend-smoke
.\tests\native-agent\run-d03.ps1 -AgentRepo ..\telemetry-agent -AllowNativeMutations
```

The runner prompts for the administrator identifier and password once. It logs in
via the real JSON IAM API, refreshes tokens before expiry, and passes invitation
secrets to the native CLI through a redirected pipe. No clipboard, secret command
arguments, on-disk bearer token cache or printed auth response. The Agent retains
its own protected credentials as normal. The runner retains the old materialized
OTLP bearer in memory only to verify HTTP rejection after revocation/re-enrollment.
Python cannot guarantee zeroization of immutable strings; process exit bounds
retention. Do not attach raw process dumps or secret files to evidence.

For an already enrolled disposable local test Agent, explicitly authorize replacing
that Node (its exact UUID must match the local installation returned by Core):

```powershell
.\tests\native-agent\run-d03.ps1 -AgentRepo ..\telemetry-agent `
  -ReplaceTestNode '<existing-local-test-node-uuid>' -AllowNativeMutations
```

It revokes the existing binding, waits for COMPLETED/revoked state, then calls the
Agent's supported external uninstaller. It never clears MongoDB or manually deletes
uncertain Agent state. If the installation is partial, stopped/unreachable, or the
uninstaller leaves files, the runner stops; reconcile manually before retrying.
The new run creates a separate Site/Room/Rack/Node using real authenticated APIs.

## Acceptance sequence

1. Validate elevated host, normal Docker project/port mapping, signed host and unlink configuration.
2. Build and install native Agent, verify pre-enrollment state; create mapped ACTIVE Node.
3. Create invitation, enroll with native CLI, restart service; poll for exact active Core binding and ready Collector; verify authenticated OpAMP log and advancing Agent-attributed CPU values in Prometheus.
4. Restart again; same Agent/host/binding and OTLP bearer, reconnect and resume metrics.
5. Submit unlink; poll the returned operation to COMPLETED; verify revoked binding/installation, rejection of live old OpAMP session, no successful export growth and increasing failures.
6. Re-enroll the same installation; verify new credential/binding, old binding still revoked, OpAMP and real telemetry recover.
7. Probe actual HTTPS ingress using the Agent's existing OTLP bearer: malformed empty resource list intentionally reaches payload validation (400) with a valid credential, but the revoked credential must receive 401 before validation. Retest old bearer after re-enrollment. No synthetic metrics are ingested by the probe.

Polls are deadline-bound (180 seconds per readiness condition, two-second intervals).
HTTP/process timeouts are bounded; mutation POSTs are not blindly replayed. If any
operation fails or has uncertain outcome, stop and preserve the exact IDs/state.
The JSON evidence contains steps, run/source IDs, operation IDs and nonsecret results.
The path is printed; copy the evidence to a protected location before temporary
files are removed. A successful run intentionally leaves its new Agent and binding
active. Repeated runs use explicit replacement of that disposable Node. No cleanup
on failure, no automatic unlink of other Nodes, no forced Restate registration.

## Scope

Windows host metrics; not Linux, Docker workload collection, native maintenance
(no public enter/exit API), Supervisor instance UID continuity, old OpAMP credential
replay after re-enrollment, or Restate journal-expiration/pause tests. CORS browser
smoke and VPS exposure are independent. Unit tests exercise helper logic only;
run the full Windows script before claiming automated acceptance.
