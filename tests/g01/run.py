"""Normal-stack G01 acceptance on a disposable Administrator Windows host."""
import argparse
import ctypes
import getpass
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time
import uuid
import warnings

ROOT = Path(__file__).resolve().parents[2]
# Reuse stable D03 helpers, not its obsolete Fleet routes or lifecycle driver.
D03 = ROOT / 'tests/native-agent'
sys.path.insert(0, str(D03))
spec = importlib.util.spec_from_file_location('run_d03', D03 / 'run.py')
d03 = importlib.util.module_from_spec(spec)
sys.modules['run_d03'] = d03
spec.loader.exec_module(d03)
from support import (Core, Failure, command, host_lock, otlp_auth_probe,
                     read_otlp_token, require, save_evidence, status, wait, json_request, request)
from checks import (active, association_id, detail, disconnect_and_persist,
                    heartbeat, history, inventory, unlink, utc)
from windows import silent_timeout

SERVICE = d03.SERVICE
DATA = Path(os.environ.get('ProgramData', 'C:/ProgramData')) / 'AR-IMMS/Telemetry Agent'
INSTALL = Path(os.environ.get('ProgramFiles', 'C:/Program Files')) / 'AR-IMMS/Telemetry Agent'
FLEET_CA = ROOT / 'generated/pki-three/ca/fleet/root.crt'
OTLP_CA = ROOT / 'generated/pki-three/ca/ingress/root.crt'
COMPOSE = ['docker', 'compose', '--env-file', '.env', '-p', 'ar-imms', '-f', 'compose.yaml', '-f', 'compose.local.yaml', '-f', 'compose.bootstrap.yaml']


class Evidence:
    def __init__(self, root):
        root.mkdir(parents=True, exist_ok=True)
        self.directory = Path(tempfile.mkdtemp(prefix='g01-', dir=root))
        self.path = self.directory / 'evidence.json'
        self.data = {'run_id': str(uuid.uuid4()), 'started_at': utc(), 'status': 'RUNNING',
                     'steps': [], 'facts': {}, 'limitations': [
                         'Windows normal stack only; separate ar-imms-durability FM11-B fault suite, remote CI, release and production deployment excluded.',
                         'Old OpAMP token replay is tested at verifier layer; multi-agent public pagination is exercised only when multiple Agents exist.',
                         'Topology and audit fixtures are retained; no MongoDB or Restate reset.']}
        self.save()
        print('Evidence:', self.directory, flush=True)

    def save(self):
        save_evidence(self.path, self.data)

    def record(self, key, value):
        self.data['facts'][key] = value
        self.save()

    def note(self, message):
        print(message, flush=True)
        with (self.directory / 'steps.log').open('a', encoding='utf-8') as f:
            f.write(utc() + ' ' + message + '\n')

    def begin(self, label):
        self.data['current_step'] = label
        self.save()
        self.note('RUN: ' + label)

    def passed(self, label):
        self.data['steps'].append({'step': label, 'status': 'PASS', 'at': utc()})
        self.save()
        self.note('PASS: ' + label)

    def gate(self, label, args, cwd, seconds=1800):
        self.begin(label)
        log = self.directory / (label + '.log')
        # Gate logs are local-only, may contain compiler/test diagnostics. Never log IAM/native secrets.
        with log.open('wb') as f:
            try:
                with subprocess.Popen([str(x) for x in args], cwd=cwd, stdout=f, stderr=subprocess.STDOUT) as process:
                    deadline = time.monotonic() + seconds
                    try:
                        while True:
                            remaining = deadline - time.monotonic()
                            if remaining <= 0:
                                raise subprocess.TimeoutExpired(args, seconds)
                            try:
                                code = process.wait(timeout=min(15, remaining))
                                if code:
                                    raise subprocess.CalledProcessError(code, args)
                                break
                            except subprocess.TimeoutExpired:
                                self.note('RUNNING: ' + label + ' | ' + log.name)
                    except BaseException:
                        if process.poll() is None:
                            # Only terminate the process tree created by this gate.
                            subprocess.run(['taskkill', '/PID', str(process.pid), '/T', '/F'],
                                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30, check=False)
                            if process.poll() is None:
                                process.kill()
                        raise
            except subprocess.TimeoutExpired:
                raise Failure(f'{label} timed out; inspect {log.name} and child processes') from None
            except (OSError, subprocess.CalledProcessError):
                raise Failure(f'{label} failed; inspect {log.name}') from None
        self.passed(label)

    def logs(self):
        # Save selected structured Fleet messages, not raw Docker logs, JWTs, or config dumps.
        messages = ('OpAMP connection established', 'OpAMP connection closed', 'OpAMP message could not be decoded',
                    'OpAMP transport operation failed', 'Handling invocation', 'Invocation completed successfully')
        try:
            raw = command(['docker', 'logs', '--since', self.data['started_at'], d03.FLEET], combined=True, timeout=30)
            rows = []
            for line in raw.splitlines():
                message = next((m for m in messages if f'msg="{m}"' in line), None)
                timestamp = re.search(r'\btime=([0-9TZ:.+\-]+)', line)
                if message and timestamp:
                    row = {'at': timestamp[1], 'message': message}
                    agent = re.search(r'\bagent_id=([0-9a-fA-F-]{36})\b', line)
                    method = re.search(r'\bmethod=([A-Za-z0-9_/]+)', line)
                    if agent: row['agent_id'] = agent[1]
                    if method: row['method'] = method[1]
                    rows.append(row)
            self.record('fleet_log_events', rows)
        except Failure:
            self.record('fleet_log_collection', 'unavailable')


def compose(*args):
    return command([*COMPOSE, *args], cwd=ROOT / 'deploy', timeout=180, label='Normal Compose')


def local_preflight(args):
    require(os.name == 'nt' and ctypes.windll.shell32.IsUserAnAdmin(), 'Run elevated Windows PowerShell 7.4+')
    require(not os.environ.get('DOCKER_HOST'), 'Unset DOCKER_HOST; local Docker Desktop only')
    endpoint = command(['docker', 'context', 'inspect', '--format', '{{.Endpoints.docker.Host}}'])
    require(endpoint.startswith('npipe://'), 'Local Docker Desktop required')
    require(not args.reuse_test_node or args.use_existing_stack, 'Reuse requires --use-existing-stack')
    running = command(['docker', 'ps', '--filter', 'label=com.docker.compose.project=ar-imms', '--format', '{{.Names}}'])
    require(bool(running) == args.use_existing_stack, 'Existing running stack requires --use-existing-stack; otherwise stop it explicitly before bootstrap')
    present = d03.service_exists() or DATA.exists() or INSTALL.exists()
    require(bool(present) == bool(args.reuse_test_node), 'Existing/partial Agent: use explicit disposable test Node reuse or reconcile manually; no automatic uninstall')
    if args.reuse_test_node:
        require(d03.service_exists() and (DATA / 'state.db').is_file(), 'Incomplete Agent installation; preserve state')
        require(d03.ps(f'(Get-Service {SERVICE}).Status.ToString()') == 'Running', 'Reusable Agent must already be running')
    for tool in ('git', 'docker', 'go', 'pwsh') + (() if args.skip_quality_gates else ('make', 'node', 'buf')):
        require(shutil.which(tool), 'Missing tool: ' + tool)


def repos_and_gates(args, e):
    repos = {name: args.projects_root / name for name in ('core-backend', 'fleet-manager', 'telemetry-agent', 'ar-imms-infra')}
    require(repos['ar-imms-infra'].resolve() == ROOT, 'Projects root must contain this Infra checkout')
    pins = {}
    for name, repo in repos.items():
        require(repo.is_dir(), 'Missing checkout: ' + name)
        e.record(name + '_source', {'commit': command(['git', '-C', repo, 'rev-parse', 'HEAD']),
                                    'dirty': bool(command(['git', '-C', repo, 'status', '--porcelain']))})
        if name != 'ar-imms-infra':
            shared = repo / 'docs/shared'
            require((shared / 'contracts/fleet-management/proto/arimms/fleet/v1/fleet.proto').is_file(), 'Missing shared contracts: ' + name)
            require(Path(command(['git', '-C', shared, 'rev-parse', '--show-toplevel'])).resolve() == shared.resolve(), 'Shared checkout is not a separate Git repository: ' + name)
            pins[name] = command(['git', '-C', shared, 'rev-parse', 'HEAD'])
            require(not command(['git', '-C', shared, 'status', '--porcelain']), 'Shared contract checkout dirty: ' + name)
    require(len(set(pins.values())) == 1, 'Shared contracts differ across repositories')
    e.record('shared_contract_pins', pins)
    if args.skip_quality_gates:
        e.record('quality_gates', 'SKIPPED by explicit request; not full G01 acceptance')
        return repos
    fleet, core, agent = (repos[x] for x in ('fleet-manager', 'core-backend', 'telemetry-agent'))
    for name, repo in repos.items():
        e.gate(name + '-diff-check', ['git', 'diff', '--check', 'HEAD'], repo, seconds=60)
    proto = fleet / 'docs/shared/contracts/fleet-management/proto'
    e.gate('shared-buf-lint', ['buf', 'lint'], proto)
    e.gate('shared-buf-build', ['buf', 'build'], proto)
    e.gate('fleet-contract-drift', ['pwsh', '-NoProfile', '-File', 'scripts/ci/check-proto-gen.ps1'], fleet)
    e.gate('core-contract-drift', ['node', 'scripts/check-proto-gen.mjs'], core)
    e.gate('fleet-ci', ['make', '-j4', 'ci'], fleet)
    e.gate('core-ci', ['make', '-j4', 'ci'], core)
    e.gate('fleet-opamp-wire', ['go', 'test', '-count=1', '-v', './internal/contexts/identity/application/usecase/...', './internal/contexts/identity/delivery/opamp/...'], fleet)
    # Official runner owns its temporary Mongo container; refuse to take over an existing one.
    existing = command(['docker', 'ps', '-a', '--filter', 'name=^/fleet-mongo-test$', '--format', '{{.ID}}'])
    require(not existing, 'Existing Fleet integration container: finish/clean it explicitly before full run')
    try:
        e.gate('fleet-mongo-integration', ['pwsh', '-NoProfile', '-File', 'scripts/integration-test.ps1', 'run'], fleet, seconds=900)
        log = (e.directory / 'fleet-mongo-integration.log').read_text(encoding='utf-8', errors='replace')
        for name in ('TestVerifierBindingAndRevocationFence', 'TestRevokedAgentCanReEnrollWithoutLosingCredentialHistory', 'TestRegistryReadsRepresentNodeLessAndRevokedOnlyAgents', 'TestLatestObservationPersistsAndIsGenerationScoped', 'TestTargetedReEnrollmentAndOrdinaryReuseRejection'):
            require(re.search(r'(?m)^--- PASS: ' + name + r' \(', log), 'Missing executed integration test: ' + name)
        require('--- SKIP:' not in log, 'Mongo integration test skipped')
        e.passed('required Mongo assertions executed without skip')
    finally:
        # Official runner normally cleans in finally. Do not remove a container we did not create.
        if command(['docker', 'ps', '-a', '--filter', 'name=^/fleet-mongo-test$', '--format', '{{.ID}}']):
            e.gate('fleet-mongo-cleanup', ['pwsh', '-NoProfile', '-File', 'scripts/integration-test.ps1', 'down'], fleet, seconds=120)
    e.gate('agent-architecture', ['pwsh', '-NoProfile', '-File', 'scripts/check-architecture.ps1'], agent)
    e.gate('agent-unit', ['go', 'test', '-count=1', './...'], agent)
    e.gate('agent-race', ['go', 'test', '-race', '-count=1', './...'], agent)
    e.gate('agent-vet', ['go', 'vet', './...'], agent)
    e.gate('agent-build', ['go', 'build', './...'], agent)
    e.gate('g01-runner-unit', [sys.executable, '-m', 'unittest', 'discover', '-s', 'tests/g01', '-v'], ROOT)
    e.gate('infra-bootstrap-unit', [sys.executable, '-m', 'unittest', 'discover', '-s', 'tests/bootstrap', '-v'], ROOT)
    return repos


def enroll(core, binary, node, e, agent=None):
    prefix = 'replacement_' if agent else 'initial_'
    body = {'node_id': node}
    if agent: body['target_agent_id'] = agent
    key = str(uuid.uuid4())
    e.record(prefix + 'idempotency_key', key)
    invitation = core.call('/fleet/invitations', method='POST', body=body, headers={'Idempotency-Key': key}, expected=201)
    require(invitation['node_id'] == node and invitation['status'] == 'PENDING', 'Invitation receipt mismatch')
    e.record(prefix + 'invitation_id', invitation['invitation_id'])
    e.record(prefix + 'operation_id', invitation['operation_id'])
    args = [binary, 'enroll', '--fleet-origin', 'https://127.0.0.1:28081', '--fleet-ca-file', FLEET_CA,
            '--provision-supervisor', '--invitation-stdin', '--state-path', DATA / 'state.db']
    if agent: args.append('--re-enroll')
    token = invitation.pop('invitation_token')
    try:
        output = command(args, secret=token + '\n', timeout=120, label='Native enrollment')
    finally:
        token = None
    match = re.search(r'Fleet enrollment active: agent=(\S+) node=(\S+) credential=(\S+)', output)
    require(match and match[2] == node and (not agent or match[1] == agent), 'Native enrollment receipt mismatch')
    agent_id = str(uuid.UUID(match[1]))
    e.record(prefix + 'credential_id', match[3])
    return agent_id, match[3], 'fleet:' + invitation['invitation_id']


def native_lifecycle(args, e, repos, core, binary):
    if args.reuse_test_node:
        node = str(uuid.UUID(args.reuse_test_node))
        agent = str(uuid.UUID(status()['environmentEvidence']['agent_id']))
        current = wait('existing disposable Agent', lambda: active(core, agent, node))
        old = association_id(current)
        e.record('initial_enrollment', 'existing active fixture; fresh install/enrollment not repeated')
        first_credential = None
    else:
        e.begin('native install and initial enrollment')
        listeners = d03.ps('''$ErrorActionPreference = 'Stop'; Get-NetTCPConnection | Where-Object { $_.State -eq 'Listen' -and $_.LocalPort -in 13133,13134,18889 } | Select-Object -ExpandProperty LocalPort''')
        require(not listeners, 'Native runtime port already occupied')
        command([binary, 'install', '--config-root', repos['telemetry-agent'] / 'configs', '--gateway-endpoint', '127.0.0.1:14319',
                 '--otlp-ca-file', OTLP_CA, '--opamp-server-url', 'wss://127.0.0.1:28082/v1/opamp', '--opamp-credential-source', 'fleet'], timeout=600, label='Native install')
        wait('pre-enrollment state', lambda: status()['collectorState'] == 'stopped' and d03.service_exists())
        node = d03.create_node(core, e.data['run_id'], e.record)
        agent, first_credential, old = enroll(core, binary, node, e)
        d03.restart()
        current = wait('initial native Agent online', lambda: active(core, agent, node))
        require(association_id(current) == old, 'Initial association mismatch')
        e.passed('fresh native install and initial enrollment')
    e.record('agent_id', agent)
    e.record('node_id', node)
    e.record('initial_association_id', old)
    e.begin('inventory and native telemetry baseline')
    e.record('initial_detail', current)
    e.record('initial_inventory', inventory(core, current))
    e.record('heartbeat', heartbeat(core, agent, current))
    host = wait('Collector ready', lambda: d03.ready(agent))
    old_token = read_otlp_token(DATA)
    e.record('initial_otlp_auth_status', otlp_auth_probe(OTLP_CA, old_token, 400))
    samples = d03.telemetry(agent)
    e.record('initial_prometheus_series_count', len(samples))
    e.passed('inventory, heartbeat, capabilities and attributed metrics')
    e.begin('graceful disconnect, Fleet restart and persistence')
    disconnect_and_persist(core, agent, node, compose, e.record)
    require(wait('Collector ready after reconnect', lambda: d03.ready(agent)) == host, 'Host identity changed')
    require(read_otlp_token(DATA) == old_token, 'OTLP credential changed on ordinary restart')
    e.passed('disconnect, persistence, staleness and reconnect')
    e.begin('silent timeout and automatic recovery')
    silent_timeout(core, agent, node, e.record)
    e.passed('native silent timeout and automatic reconnect')
    e.begin('revoke and reject old OTLP credential')
    operation = unlink(core, old, agent, e.record)
    e.record('old_otlp_after_revoke', otlp_auth_probe(OTLP_CA, old_token, 401))
    e.passed('revocation, proactive disconnect and OTLP network rejection')
    e.begin('targeted re-enrollment')
    d03.ps(f'$ErrorActionPreference="Stop"; Stop-Service {SERVICE}')
    new_agent, new_credential, new = enroll(core, binary, node, e, agent)
    require(new_agent == agent and new != old and (not first_credential or new_credential != first_credential), 'Re-enrollment did not preserve Agent/new generation')
    d03.ps(f'$ErrorActionPreference="Stop"; Start-Service {SERVICE}')
    final = wait('replacement active', lambda: active(core, agent, node, old))
    require(association_id(final) == new, 'Replacement association mismatch')
    require(wait('replacement Collector ready', lambda: d03.ready(agent)) == host, 'Host identity changed after re-enrollment')
    new_token = read_otlp_token(DATA)
    require(old_token != new_token, 'OTLP credential did not rotate')
    e.record('new_otlp_auth_status', otlp_auth_probe(OTLP_CA, new_token, 400))
    e.record('old_otlp_after_re_enroll', otlp_auth_probe(OTLP_CA, old_token, 401))
    final_samples = d03.telemetry(agent, samples)
    e.record('replacement_prometheus_series_count', len(final_samples))
    e.record('replacement_detail', final)
    e.record('replacement_inventory', inventory(core, final))
    e.record('association_history_and_audit', history(core, agent, node, old, new, operation))
    e.passed('targeted re-enrollment, history, cursor pagination, audit and telemetry recovery')
    return agent, new


def login(args):
    base = 'http://127.0.0.1:18080/api/v1'
    identifier = args.identifier or input('Admin username/email: ').strip()
    with warnings.catch_warnings():
        warnings.simplefilter('error', getpass.GetPassWarning)
        password = getpass.getpass('Admin password: ')
        tokens = json_request(base + '/auth/login', method='POST', body={'identifier': identifier, 'password': password})['data']
        if tokens.get('must_change_password'):
            require(input('Initial admin password change required. Change this disposable local account now? [y/N] ').strip().lower() == 'y', 'Initial password change declined')
            new = getpass.getpass('New admin password (12+ chars): ')
            require(len(new) >= 12 and new == getpass.getpass('Confirm new admin password: '), 'Password confirmation failed')
            changed = json_request(base + '/auth/change-password', method='POST', token=tokens['access_token'],
                                   body={'current_password': password, 'new_password': new})['data']
            require(changed.get('changed') is True, 'Initial password change failed')
            password = new
            tokens = json_request(base + '/auth/login', method='POST', body={'identifier': identifier, 'password': password})['data']
        require(not tokens.get('must_change_password'), 'Initial password change still required')
        core = Core.__new__(Core)
        core.base = base
        core.token, core.refresh = tokens['access_token'], tokens['refresh_token']
        core.expiry = time.monotonic() + int(tokens['expires_in'])
        return core


def main(args):
    local_preflight(args)
    e = Evidence(args.evidence_root)
    core = None
    owned_stack = False
    native_pass = False
    try:
        repos = repos_and_gates(args, e)
        if not args.use_existing_stack:
            owned_stack = True
            e.gate('normal-stack-bootstrap', [sys.executable, 'scripts/bootstrap.py'], ROOT, seconds=1800)
        else:
            e.record('stack', 'existing; image rebuild and source equivalence not asserted')
        d03.preflight()
        require(FLEET_CA.is_file() and OTLP_CA.is_file(), 'Missing public CA PEMs')
        for container in (d03.CORE, d03.FLEET, d03.INGRESS):
            e.record(container + '_image_id', d03.inspect(container, '{{.Image}}'))
        e.begin('Core authenticated preflight')
        core = login(args)
        core.call('/fleet/agents?limit=1')
        e.passed('Core-to-Fleet authenticated gRPC read')
        with tempfile.TemporaryDirectory(prefix='g01-agent-build-') as work:
            binary = Path(work) / 'agentctl.exe'
            e.gate('agentctl-build', ['go', 'build', '-o', binary, './cmd/agentctl'], repos['telemetry-agent'], seconds=600)
            agent, new = native_lifecycle(args, e, repos, core, binary)
            native_pass = True
            if not args.reuse_test_node and not args.keep_environment:
                e.begin('cleanup fresh native fixture')
                unlink(core, new, agent, e.record, prefix='cleanup_')
                command([binary, 'uninstall'], timeout=600, label='Native uninstall')
                wait('service removed', lambda: not d03.service_exists(), seconds=60)
                require(not DATA.exists() and not INSTALL.exists(), 'Uninstaller left paths; preserve and inspect')
                e.passed('fresh Agent revoked and uninstalled; history retained')
            else:
                e.record('native_cleanup', 'retained active test Agent by explicit reuse/keep policy')
        e.logs()
        if time.monotonic() >= core.expiry - 30:
            core.auth('refresh', {'refresh_token': core.refresh})
        request(core.base + '/auth/logout', method='POST', token=core.token, expected=204)
        if owned_stack and not args.keep_environment:
            e.begin('stop runner-started normal stack; preserve volumes')
            compose('stop')
            e.passed('runner-started stack stopped')
        e.data['status'] = 'PARTIAL' if args.skip_quality_gates or args.use_existing_stack or args.reuse_test_node else 'PASS'
    except BaseException as exc:
        e.data['status'] = 'FAIL'
        e.data['failure_type'] = type(exc).__name__
        e.data['steps'].append({'step': e.data.get('current_step', 'preflight'), 'status': 'FAIL', 'at': utc()})
        if isinstance(exc, Failure): e.data['failure'] = str(exc)
        e.record('failure_cleanup', 'preserve normal stack and native fixture for inspection; no database reset or blind mutation retry')
        e.logs()
        raise
    finally:
        if core: core.close()
        e.data['native_lifecycle_passed'] = native_pass
        e.data['finished_at'] = utc()
        e.save()
        e.note('RESULT: ' + e.data['status'] + ' | Evidence: ' + str(e.directory))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--projects-root', type=Path, required=True)
    parser.add_argument('--evidence-root', type=Path, required=True)
    parser.add_argument('--identifier')
    parser.add_argument('--reuse-test-node')
    parser.add_argument('--use-existing-stack', action='store_true')
    parser.add_argument('--allow-native-mutations', action='store_true', required=True)
    parser.add_argument('--keep-environment', action='store_true')
    parser.add_argument('--skip-quality-gates', action='store_true')
    try:
        args = parser.parse_args()
        with host_lock():
            main(args)
    except (Failure, KeyboardInterrupt) as exc:
        print('G01 FAIL:', str(exc) if isinstance(exc, Failure) else 'interrupted', file=sys.stderr)
        sys.exit(1)
    except Exception as exc:
        print('G01 FAIL: unexpected ' + type(exc).__name__, file=sys.stderr)
        sys.exit(1)
