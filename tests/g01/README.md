# G01 — local Windows end-to-end acceptance

One command runs local quality gates, real MongoDB integration, normal local
bootstrap and native Agent lifecycle. Requires **Administrator PowerShell 7.4+**,
Python 3.10+, local Docker Desktop (named pipe), trusted matching sibling source
checkouts, Go, Make, Node/pnpm and pinned Buf/proto generators. Core lockfile
dependencies must be installed. Use only a disposable test host/Node, never a
production-managed installation. Do not run other lifecycle tests or modify the
stack/Agent while this runner is active. Existing D03 helpers are reused, but
its legacy public Fleet routes are not invoked.

## Full run (fresh native Agent)

Run from the `ar-imms-infra` root. Default ports and sibling layout are required.
The normal `ar-imms` stack must not already be running; stop it explicitly if
appropriate. No native Agent service/data/install paths may already exist.

```powershell
.\tests\g01\run-g01.ps1 -AllowNativeMutations
```

The runner runs quality gates and then calls `scripts/bootstrap.py` to provision
or reuse local configuration/PKI, build images, start Compose services, seed Core
and register signed Restate definitions. It does not regenerate shared contracts
or alter Git pins; codegen drift gates must pass. Existing legacy databases need
the previously approved clean cutover before bootstrap. Never automatically
reset volumes or apply a production migration. If the initial administrator
requires a password change, the runner prompts for explicit consent and a new
password; retrieve the initial password privately from `deploy/env/core.env`.

## Current active disposable local Agent (non-destructive to installation)

```powershell
.\tests\g01\run-g01.ps1 -AllowNativeMutations -UseExistingStack -ReuseTestNode '<node-uuid>'
```

The runner validates the local Agent's actual Node against this exact UUID.
It then uses the existing enrollment as its baseline, restarts Fleet and Agent,
suspends/resumes the owned Supervisor, revokes the association and re-enrolls
the same Agent. **Credentials rotate and a new active association is created**;
the old enrollment cannot be restored. Existing Agent/service/stack remain
running after success, with both associations retained for audit. No reinstall.
Existing image/source equivalence and fresh install/initial enrollment are not
asserted in reuse mode. This is reported as PARTIAL even if every selected test
passes. `-UseExistingStack` alone is allowed on a host with no native Agent.

Optional flags: `-ProjectsRoot <parent-of-four-repos>`, `-Identifier <admin>`,
`-EvidenceRoot <private-local-directory>`, `-KeepEnvironment` (leave newly
created Agent/stack running for inspection), `-SkipQualityGates` (explicitly
partial, useful only when unchanged source already passed gates).

## Acceptance checkpoints

| Slice | Automated verification |
|---|---|
| G01.1 | Matching shared commit, Buf lint/build and generated contract drift; native identity; ordinary duplicate rejection and Mongo schema fail-closed |
| G01.2 | Initial invitation, install/enroll, Core/Fleet integration, targeted same-Agent re-enrollment, transaction/idempotency/rollback tests |
| G01.3 | OpAMP wire tests, real heartbeat, graceful disconnect, silent timeout, automatic reconnect, proactive revoke |
| G01.4 | Runtime/health observation persistence after Fleet restart, UNKNOWN connectivity, STALE evidence, fresh reports after reconnect |
| G01.5 | Native health/capability resolution; remote config disabled in G01 |
| G01.6 | Agent detail, list, search, filters, cursor, exact association lookup, history, actor-attributed audit |
| G01.7 | Core/Fleet local CI, Agent architecture/unit/race/vet/build, actual Mongo credential verifier and fencing, live old/new OTLP ingress auth, real Prometheus metrics |
| G01.8 | Normal local source build and smoke only; remote CI/image publish/VPS release remain external |

Silent timeout uses the test-only Windows `NtSuspendProcess` / `NtResumeProcess`
APIs on the service-owned pinned Supervisor, checks PID/path/creation identity,
observes 90s policy plus sweep/scheduling tolerance (89–105s), and resumes in
`finally`. It does not silently restart the Agent to turn a failed automatic
reconnect into PASS. If the runner is forcibly terminated during suspension,
resume the verified Supervisor or restart the disposable Agent service manually.
The normal stack can transiently become unavailable during Fleet restart.

Old OTLP bearer stays in memory only; send an intentionally empty resource list
through actual TLS ingress. Active bearer must get HTTP 400 (after auth), revoked
bearer HTTP 401 both before and after re-enrollment; no fabricated telemetry is
ingested. Old OpAMP bearer replay is covered by actual Mongo verifier tests,
not by extraction of DPAPI secrets or a live replay. Multi-agent public pagination
is checked against available records; if only one Agent exists, repository
integration covers multiple Agents. G01 does not claim all Agent CI feature
matrices or Linux E2E. The earlier G01.2 FM11-B crash-recovery suite uses a different, fault-enabled
`ar-imms-durability` stack; it remains a separate runner and is intentionally
not invoked against normal `ar-imms`. Remote CI and production release are
explicitly excluded.

## Logs, ownership and cleanup

Default evidence is `%LOCALAPPDATA%/AR-IMMS/G01-Evidence/g01-*/`:

- `evidence.json`: run ID, source commits/dirty flags, image IDs, nonsecret
  API checkpoints, operation IDs, timeout samples, history, result/limitations.
- `steps.log`: progress, timestamp and step outcome.
- `*.log`: local quality gate/build/bootstrap stdout and stderr; inspect locally,
  never commit or share them wholesale. The runner does not print credential
  responses, env dumps, protected token files or native CLI output. Selected Fleet
  log events are normalized into JSON; raw service logs are not collected.

The official Fleet Mongo runner creates and removes its own temporary
`fleet-mongo-test` container (port 27018), with no pre-existing container takeover.
The full fresh run revokes its own new association, uses the supported Agent
uninstaller, removes the temporary CLI build, logs out, and stops the normal
Compose stack **only if started by this run**. Preserve MongoDB/Restate/PKI
volumes and topology/audit records intentionally; never `down -v`, prune,
remove other containers or delete user Agent paths. For an existing stack,
only runner-created native fixtures are cleaned by default.

On failure the test exits nonzero, retains the stack/native fixture and exact
IDs for diagnosis, resumes the Supervisor if possible, and cleans integration
resources and temporary build. Do not blindly replay mutation requests. Review
`evidence.json` and reconcile the failed checkpoint before re-running. A partial
selected-mode pass returns exit 0 with `status: PARTIAL`; full local run returns
`PASS`. This does not represent G01.8 production release acceptance.

## Runner helper unit tests

```powershell
python -m unittest discover -s tests/g01 -v
```

This exercises pure assertions without running Windows APIs, Docker or live
services. Full Windows execution is required to validate the runner itself.
