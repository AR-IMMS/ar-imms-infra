"""D03 real Windows host acceptance. No mocks, database writes or volume resets."""
import argparse
import ctypes
import datetime as dt
import getpass
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import urllib.parse
import uuid
import warnings

from support import (Core, Failure, command, counters, host_lock, json_request,
                     log_contains, otlp_auth_probe, read_otlp_token, require, save_evidence, status, wait)

ROOT = Path(__file__).resolve().parents[2]
SERVICE = 'ar-imms-telemetry-agent'
CORE = 'ar-imms-core-backend-1'
FLEET = 'ar-imms-fleet-manager-1'
PROM = 'ar-imms-prometheus-1'
INGRESS = 'ar-imms-otlp-ingress-1'


def utc():
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')


def ps(script):
    return command(['pwsh', '-NoProfile', '-NonInteractive', '-Command', script],
                   timeout=60, label='Windows service operation')


def service_exists():
    return ps(f'if (Get-Service {SERVICE} -ErrorAction SilentlyContinue) {{ "yes" }}') == 'yes'


def inspect(container, template):
    return command(['docker', 'inspect', '--format', template, container])


def preflight():
    require(os.name == 'nt' and ctypes.windll.shell32.IsUserAnAdmin(),
            'Run from elevated Windows PowerShell')
    require(not os.environ.get('DOCKER_HOST'), 'Unset DOCKER_HOST before native local acceptance')
    endpoint = command(['docker', 'context', 'inspect', '--format', '{{.Endpoints.docker.Host}}'])
    require(endpoint.startswith('npipe://'), 'Use local Docker Desktop context, not a remote daemon')
    for container, service in [(CORE, 'core-backend'), (FLEET, 'fleet-manager'),
                               (PROM, 'prometheus'), (INGRESS, 'otlp-ingress')]:
        require(inspect(container, '{{index .Config.Labels "com.docker.compose.project"}}') == 'ar-imms',
                'Only the normal local Compose project is supported')
        require(inspect(container, '{{index .Config.Labels "com.docker.compose.service"}}') == service,
                'Unexpected Compose service')
        require(inspect(container, '{{.State.Running}}') == 'true', f'{service} not running')
    for container, internal, external in [(CORE, '8080', '18080'), (FLEET, '18081', '28081'),
                                          (FLEET, '18082', '28082'), (INGRESS, '4317', '14319')]:
        mapping = inspect(container, '{{json (index .NetworkSettings.Ports "' + internal + '/tcp")}}')
        require(json.loads(mapping) == [{'HostIp': '127.0.0.1', 'HostPort': external}],
                f'Unexpected normal port mapping for {container}')
    env = inspect(CORE, '{{range .Config.Env}}{{println .}}{{end}}').splitlines()
    require('FLEET_UNLINK_API_ENABLED=true' in env and 'RESTATE_HOST_ENABLED=true' in env
            and 'RESTATE_ALLOW_UNSIGNED_REQUESTS=false' in env
            and any(re.fullmatch(r'FLEET_OPERATION_SUBMISSION_KEY=[a-fA-F0-9]{64}', x) for x in env)
            and any(x.startswith('RESTATE_IDENTITY_KEYS=') and x.split('=', 1)[1] for x in env),
            'Unlink requires official enabled configuration and signed Restate host')
    require(json_request('http://127.0.0.1:18080/health/ready')['status'] == 'ok', 'Core not ready')


def create_node(core, run_id, record):
    base = '/asset-topology'
    dc = core.call(base + '/data-centers/default')
    def post(path, body, headers=None):
        return core.call(base + path, method='POST', body=body, headers=headers, expected=201)
    name = 'd03-' + run_id
    site = post(f'/data-centers/{dc["id"]}/sites', {'name': name})
    record('site_id', site['id'])
    room = post(f'/sites/{site["id"]}/rooms', {'name': name, 'width_mm': 4000,
                                               'depth_mm': 4000, 'grid_snap_mm': 1000})
    record('room_id', room['id'])
    layout = core.call(f'{base}/rooms/{room["id"]}/map')
    rack = post(f'/rooms/{room["id"]}/racks', {'name': name, 'column': 0, 'row': 0,
                'rotation': 0, 'u_capacity': 42}, {'If-Match': f'"{layout["layout_revision"]}"'})
    record('rack_id', rack['id'])
    node = post('/assets', {'name': name, 'asset_type': 'NODE'})
    record('node_id', node['id'])
    post(f'/assets/{node["id"]}/placement', {'rack_id': rack['id'], 'u_position': 1})
    actual = core.call(f'{base}/assets/{node["id"]}')
    require(actual['lifecycle_state'] == 'ACTIVE' and actual['current_placement'], 'Node not eligible')
    return node['id']


def invitation(core, node, record):
    key = str(uuid.uuid4())
    record('invitation_request_key', key)
    value = core.call('/fleet/invitations', method='POST', body={'node_id': node},
                      headers={'Idempotency-Key': key}, expected=201)
    require(value['node_id'] == node and value['status'] == 'PENDING', 'Unexpected invitation state')
    record('invitation_id', value['invitation_id'])
    record('invitation_operation_id', value['operation_id'])
    return value.pop('invitation_token')


def enroll(binary, fleet_ca, core, node, record, again=False):
    prefix = "re_enroll_" if again else "initial_"
    token = invitation(core, node, lambda k, v: record(prefix + k, v))
    args = [binary, 'enroll', '--fleet-origin', 'https://127.0.0.1:28081',
            '--fleet-ca-file', fleet_ca, '--provision-supervisor', '--invitation-stdin']
    if again:
        args.append('--re-enroll')
    try:
        output = command(args, secret=token + '\n', timeout=90, label='Native enrollment')
    finally:
        token = None
    match = re.search(r'Fleet enrollment active: agent=(\S+) node=(\S+) credential=(\S+)', output)
    require(match and match[2] == node, 'Enrollment receipt identity mismatch')
    return match[1], match[3]  # IDs only, not credential secrets.


def restart():
    since = utc()
    ps(f'$ErrorActionPreference="Stop"; Restart-Service {SERVICE}')
    return since


def ready(agent):
    value = status()
    if value['collectorState'] != 'ready' or value['status'] != 'healthy':
        return None
    require(value['environmentEvidence']['agent_id'] == agent, 'Local Agent identity changed')
    if not (value['desiredGeneration'] == value['activatedGeneration'] == value['appliedGeneration'] > 0):
        return None
    return value['environmentEvidence']['host_id']


def binding(core, agent, node, old=None):
    item = core.call('/fleet/installations/' + agent)
    if item['status'] != 'ACTIVE' or not item.get('binding'):
        return None
    b = item['binding']
    if b['id'] == old or b['status'] != 'active':
        return None
    require(item['installation_id'] == agent and item['node']['id'] == node, 'Core installation mismatch')
    actual = core.call('/fleet/bindings/' + b['id'])
    require(actual['node_id'] == node and actual['installation_id'] == agent and actual['status'] == 'active',
            'Core binding mismatch')
    return b['id']


def prometheus(agent):
    # Source ingress handler injects agent_id; Gateway exposes it as a label.
    query = 'system_cpu_time_seconds_total{agent_id="' + agent + '"}'
    url = 'http://127.0.0.1:9090/api/v1/query?' + urllib.parse.urlencode({'query': query})
    raw = command(['docker', 'exec', PROM, 'wget', '-qO-', url], label='Prometheus query')
    result = json.loads(raw)
    require(result.get('status') == 'success', 'Prometheus query failed')
    return {json.dumps(x['metric'], sort_keys=True): float(x['value'][1])
            for x in result['data']['result']}


def telemetry(agent, previous=None):
    initial = wait('Collector counters available', counters)
    wait('successful export advances', lambda: counters()['sent'] > initial['sent'])
    value = wait('Agent-attributed CPU series', lambda: prometheus(agent) or None)
    baseline = previous or value
    wait('Agent CPU sample changes in Prometheus',
         lambda: any(k in baseline and v != baseline[k] for k, v in prometheus(agent).items()))
    return prometheus(agent)


def unlink(core, binding_id, record):
    receipt = core.call('/fleet/bindings/' + binding_id + '/unlink', method='POST', expected=202)
    operation = receipt['operation_id']
    record('unlink_operation_id', operation)
    require(receipt['binding_id'] == binding_id, 'Wrong unlink target')
    def complete():
        value = core.call('/fleet/operations/' + operation)
        require(value['status'] not in ('REJECTED', 'REQUIRES_ATTENTION'), 'Unlink needs operator attention')
        return value if value['status'] == 'COMPLETED' else None
    wait('unlink COMPLETED', complete)
    old = core.call('/fleet/bindings/' + binding_id)
    require(old['status'] == 'revoked' and old['revocation_operation_id'] == operation, 'Wrong revocation receipt')


def rejection(agent, since):
    wait('Fleet rejects live old OpAMP session', lambda: log_contains(
        FLEET, since, 'OpAMP message rejected', agent))
    def failed():
        current = counters()
        return current if current['send_failed'] > 0 else None
    baseline = wait('post-revocation exporter failures', failed)
    def blocked():
        current = counters()
        require(current['sent'] == baseline['sent'], 'Old exporter still succeeds after revocation')
        return current if current['send_failed'] > baseline['send_failed'] else None
    return {'baseline': baseline, 'after': wait('old exporter fails again without successful delivery', blocked)}


def clean_existing(core, binary, data_dir, install_dir, target, record):
    """Only an explicitly identified local test Node may be replaced."""
    if not service_exists() and not data_dir.exists() and not install_dir.exists():
        return
    require(target, 'Existing Agent: use --replace-test-node only for a disposable local Node')
    require(service_exists() and (data_dir / 'state.db').is_file(),
            'Partial existing install: preserve state and reconcile manually')
    local = status()
    agent = str(uuid.UUID(local['environmentEvidence']['agent_id']))
    installation = core.call('/fleet/installations/' + agent)
    require(installation['installation_id'] == agent and installation['node']['id'] == target,
            'Existing local Agent is not bound to the explicitly authorized test Node')
    old = installation['binding']['id']
    record('replacement_agent_id', agent)
    record('replacement_binding_id', old)
    if installation['status'] == 'ACTIVE':
        unlink(core, old, lambda k, v: record('replacement_' + k, v))
    else:
        require(installation['status'] == 'REVOKED', 'Unexpected existing installation state')
    require(core.call('/fleet/bindings/' + old)['status'] == 'revoked', 'Existing binding not revoked')
    require(core.call('/fleet/installations/' + agent)['status'] == 'REVOKED', 'Existing installation not revoked')
    command([binary, 'uninstall'], timeout=600, label='Native uninstall')
    wait('existing service removed', lambda: not service_exists(), seconds=60)
    require(not data_dir.exists() and not install_dir.exists(),
            'Uninstaller left data or program paths; inspect manually, do not blindly delete state')


def main(args):
    preflight()
    repo = args.agent_repo.resolve()
    require((repo / 'cmd/agentctl').is_dir() and (repo / 'configs').is_dir(), 'Invalid Agent repository')
    fleet_ca = ROOT / 'generated/pki-three/ca/fleet/root.crt'
    otlp_ca = ROOT / 'generated/pki-three/ca/ingress/root.crt'
    require(fleet_ca.is_file() and otlp_ca.is_file(), 'Missing normal three-CA public certificates')
    data_dir = Path(os.environ['ProgramData']) / 'AR-IMMS/Telemetry Agent'
    install_dir = Path(os.environ['ProgramFiles']) / 'AR-IMMS/Telemetry Agent'
    if args.replace_test_node:
        args.replace_test_node = str(uuid.UUID(args.replace_test_node))
    elif service_exists() or data_dir.exists() or install_dir.exists():
        raise Failure('Fresh host required; explicitly authorize replacement of an existing disposable test Node')
    run_id = str(uuid.uuid4())
    work = Path(tempfile.mkdtemp(prefix='ar-imms-d03-'))
    binary = work / 'agentctl.exe'
    evidence = {'run_id': run_id, 'started_at': utc(), 'status': 'RUNNING', 'steps': [], 'facts': {},
                'scope': 'Windows normal stack; native maintenance deferred'}
    path = work / 'evidence.json'
    def record(key, value):
        evidence['facts'][key] = value
        save_evidence(path, evidence)
    def begin(label):
        evidence['current_step'] = label
        save_evidence(path, evidence)
        print('RUN:', label, flush=True)
    def step(label):
        evidence['steps'].append({'step': label, 'at': utc()})
        save_evidence(path, evidence)
        print('PASS:', label, flush=True)
    save_evidence(path, evidence)
    print('Evidence:', path, flush=True)
    core = None
    old_otlp = new_otlp = None
    try:
        identifier = args.identifier or input('Admin username/email: ').strip()
        with warnings.catch_warnings():
            warnings.simplefilter('error', getpass.GetPassWarning)
            core = Core(identifier, getpass.getpass('Admin password: '))
        step('authenticated Core login')
        begin('build native Agent')
        record('agent_source_commit', command(['git', '-C', repo, 'rev-parse', 'HEAD']))
        record('agent_source_dirty', bool(command(['git', '-C', repo, 'status', '--porcelain'])))
        command(['go', 'build', '-o', binary, './cmd/agentctl'], cwd=repo, timeout=600, label='Agent build')
        begin('prepare fresh native installation')
        clean_existing(core, binary, data_dir, install_dir, args.replace_test_node, record)
        begin('install native service')
        listeners = ps('''$ErrorActionPreference = "Stop"; $connections = @(Get-NetTCPConnection); $connections | Where-Object { $_.State -eq "Listen" -and $_.LocalPort -in 13133,13134,18889 } | Select-Object -ExpandProperty LocalPort''')
        require(not listeners, 'Native runtime port already occupied; inspect existing listener')
        command([binary, 'install', '--config-root', repo / 'configs', '--gateway-endpoint', '127.0.0.1:14319',
                 '--otlp-ca-file', otlp_ca, '--opamp-server-url', 'wss://127.0.0.1:28082/v1/opamp',
                 '--opamp-credential-source', 'fleet'], timeout=600, label='Native install')
        wait('pre-enrollment Agent state', lambda: status()['collectorState'] == 'stopped' and service_exists())
        step('fresh native installation awaiting enrollment')
        begin('create topology')
        node = create_node(core, run_id, record)
        record('node_id', node)
        step('real Core topology and placement')
        begin('enroll and verify live telemetry')
        agent, credential = enroll(binary, fleet_ca, core, node, record)
        record('agent_id', agent)
        record('initial_credential_id', credential)
        since = restart()
        host = wait('Collector ready', lambda: ready(agent))
        old = wait('initial automatic binding', lambda: binding(core, agent, node))
        record('old_binding_id', old)
        wait('OpAMP connects', lambda: log_contains(FLEET, since, 'OpAMP connection established', agent))
        samples = telemetry(agent)
        record('initial_export_counters', counters())
        record('initial_prometheus_series_count', len(samples))
        old_otlp = read_otlp_token(data_dir)
        record('initial_otlp_auth_status', otlp_auth_probe(otlp_ca, old_otlp, 400))
        step('native enrollment, binding, OpAMP and attributed metrics')
        begin('restart recovery')
        since = restart()
        require(wait('restart ready', lambda: ready(agent)) == host, 'Host identity changed')
        require(wait('binding after restart', lambda: binding(core, agent, node)) == old, 'Binding changed on restart')
        wait('OpAMP reconnects', lambda: log_contains(FLEET, since, 'OpAMP connection established', agent))
        samples = telemetry(agent, samples)
        record('restart_export_counters', counters())
        require(read_otlp_token(data_dir) == old_otlp, 'OTLP credential changed on restart')
        step('restart preserves Agent, host and binding; telemetry resumes')
        begin('unlink and verify revocation')
        since = utc()
        unlink(core, old, record)
        require(core.call('/fleet/installations/' + agent)['status'] == 'REVOKED', 'Installation not revoked')
        record('revoked_otlp_auth_status', otlp_auth_probe(otlp_ca, old_otlp, 401))
        record('revocation_export_counters', rejection(agent, since))
        step('unlink completed; old live session rejected and old exports blocked')
        begin('re-enroll and verify new binding')
        new_agent, new_credential = enroll(binary, fleet_ca, core, node, record, again=True)
        require(new_agent == agent and new_credential != credential, 'Re-enrollment identity/credential mismatch')
        record('new_credential_id', new_credential)
        since = restart()
        require(wait('re-enrollment ready', lambda: ready(agent)) == host, 'Host identity changed')
        new = wait('new automatic binding', lambda: binding(core, agent, node, old))
        record('new_binding_id', new)
        require(core.call('/fleet/bindings/' + old)['status'] == 'revoked', 'Old binding reopened')
        wait('new OpAMP connection', lambda: log_contains(FLEET, since, 'OpAMP connection established', agent))
        final_samples = telemetry(agent, samples)
        record('re_enroll_export_counters', counters())
        record('re_enroll_prometheus_series_count', len(final_samples))
        new_otlp = read_otlp_token(data_dir)
        require(new_otlp != old_otlp, 'OTLP credential did not rotate')
        record('new_otlp_auth_status', otlp_auth_probe(otlp_ca, new_otlp, 400))
        record('old_otlp_after_re_enroll_status', otlp_auth_probe(otlp_ca, old_otlp, 401))
        step('same installation, new credential/binding, old binding revoked and metrics restored')
        evidence['status'] = 'PASS'
    except BaseException as exc:
        evidence['status'] = 'FAIL'
        evidence['failure_type'] = type(exc).__name__
        if isinstance(exc, Failure):
            evidence['failure'] = str(exc)
        raise
    finally:
        old_otlp = new_otlp = None
        if core:
            core.close()
        evidence['finished_at'] = utc()
        save_evidence(path, evidence)
        print('Evidence:', path, flush=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--agent-repo', type=Path, required=True)
    parser.add_argument('--identifier')
    parser.add_argument('--replace-test-node', help='explicitly authorize unlink/uninstall of the existing local Agent on this disposable Node UUID')
    parser.add_argument('--allow-native-mutations', action='store_true', required=True,
                        help='explicitly authorize native installation and test fixture mutations')
    try:
        args = parser.parse_args()
        with host_lock():
            main(args)
    except (Failure, KeyboardInterrupt) as exc:
        print('D03 FAIL:', str(exc) if isinstance(exc, Failure) else 'interrupted', file=sys.stderr)
        sys.exit(1)
    except Exception as exc:
        # Do not leak response payloads, CLI output, credentials or tracebacks.
        print('D03 FAIL: unexpected ' + type(exc).__name__, file=sys.stderr)
        sys.exit(1)
