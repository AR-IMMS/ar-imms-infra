"""Self-contained Ticket + Zammad profile overlay on the normal local stack."""
import json
import os
import re
import secrets
import shutil
import ssl
from pathlib import Path

from deployment import build_ingress, normal_project, register, request, wait
from environment import (
    BootstrapError,
    ignored,
    merge_defaults,
    provision,
    read_env,
    render,
    require_value,
    run,
    write_private,
)

COMPOSE_FILES = (
    'compose.yaml',
    'compose.local.yaml',
    'compose.bootstrap.yaml',
    'compose.ticket.yaml',
)

BASE_CORE_RESTATE = {
    'FleetEnrollmentEvents': False,
    'AgentUnlinkWorkflow': False,
    'FleetEnrollmentEventIngress': True,
    'FleetOperationSubmission': True,
}

CASCADE_CORE_RESTATE = {
    **BASE_CORE_RESTATE,
    'AssetLifecycleCascadeWorkflow': False,
    'AssetLifecycleCascadeSubmission': True,
}

EXPECTED_RUNNING_SERVICES = {
    'mongodb',
    'restate',
    'otel-gateway',
    'prometheus',
    'tempo',
    'grafana',
    'fleet-manager',
    'core-backend',
    'otlp-ingress',
    'zammad-postgres',
    'zammad-redis',
    'zammad-memcached',
    'zammad-railsserver',
    'zammad-scheduler',
    'zammad-websocket',
    'zammad-nginx',
}

TICKET_VOLUMES = (
    'zammad-postgres-data',
    'zammad-redis-data',
    'zammad-storage',
    'zammad-tmp',
    'ticket-evidence',
)

ZAMMAD_SEED_RUBY = r"""
require 'json'

group = Group.find_by(name: 'AR-IMMS-P0') || Group.create!(
  name: 'AR-IMMS-P0',
  active: true,
  updated_by_id: 1,
  created_by_id: 1
)

ticket_obj = ObjectLookup.by_name('Ticket')
desired_screens = {
  'create_middle' => { 'ticket.agent' => { 'shown' => true, 'required' => false } },
  'edit'          => { 'ticket.agent' => { 'shown' => true, 'required' => false } },
  'view'          => { 'ticket.agent' => { 'shown' => true, 'required' => false } },
}
Ticket.reset_column_information
needs_column = !Ticket.column_names.include?('arimms_business_owner')
attr = ObjectManager::Attribute.find_by(object_lookup_id: ticket_obj, name: 'arimms_business_owner')
if attr.nil? || needs_column || attr.screens.blank?
  ObjectManager::Attribute.add(
    force: true,
    object: 'Ticket',
    name: 'arimms_business_owner',
    display: 'AR-IMMS Business Owner',
    data_type: 'integer',
    data_option: { default: nil, min: 1, max: 2_147_483_647, null: true },
    editable: true,
    active: true,
    screens: desired_screens,
    to_create: needs_column,
    to_migrate: needs_column,
    to_delete: false,
    position: 1600,
    created_by_id: 1,
    updated_by_id: 1
  )
  ObjectManager::Attribute.migration_execute if needs_column
  Ticket.reset_column_information
end
raise 'arimms_business_owner column missing on tickets table' unless Ticket.column_names.include?('arimms_business_owner')

agent_role = Role.find_by!(name: 'Agent')
admin_role = Role.find_by!(name: 'Admin')
customer_role = Role.find_by!(name: 'Customer')

service_user = User.find_by(login: 'arimms-service') || User.new(login: 'arimms-service')
service_user.assign_attributes(
  email: 'arimms-service@system.local',
  firstname: 'AR-IMMS',
  lastname: 'Service',
  active: true,
  roles: [agent_role, admin_role],
  group_ids_access_map: { group.id => ['full'] },
  updated_by_id: 1,
  created_by_id: 1
)
service_user.save!

customer_user = User.find_by(login: 'arimms-customer') || User.new(login: 'arimms-customer')
customer_user.assign_attributes(
  email: 'arimms-customer@system.local',
  firstname: 'AR-IMMS',
  lastname: 'Customer',
  active: true,
  roles: [customer_role],
  updated_by_id: 1,
  created_by_id: 1
)
customer_user.save!

required_permissions = ['ticket.agent', 'admin']
existing_token = ENV['ARIMMS_EXISTING_ZAMMAD_TOKEN'].to_s.strip
token_value = nil
if !existing_token.empty?
  token_record = Token.find_by(action: 'api', token: existing_token, user_id: service_user.id)
  if token_record&.persistent && required_permissions.all? { |perm| token_record.check?(permission: perm) }
    token_value = existing_token
  end
end
if token_value.nil?
  Token.where(user_id: service_user.id, action: 'api', name: 'arimms-core-ticket').delete_all
  token = Token.create!(
    action: 'api',
    user_id: service_user.id,
    name: 'arimms-core-ticket',
    persistent: true,
    preferences: { permission: required_permissions }
  )
  token_value = token.token
end

puts('ARIMMS_ZAMMAD_SEED=' + JSON.generate({
  group_id: group.id,
  service_user_id: service_user.id,
  customer_id: customer_user.id,
  api_token: token_value,
}))
"""


def compose(root, *args, data=None, capture=False):
    env = {k: v for k, v in os.environ.items() if not k.startswith('COMPOSE_')}
    for env_file in (root / 'deploy/.env', root / 'deploy/env/ticket.env'):
        for name in read_env(env_file):
            env.pop(name, None)
    file_args = []
    for filename in COMPOSE_FILES:
        file_args.extend(['-f', filename])
    return run(
        [
            'docker',
            'compose',
            '--env-file',
            '.env',
            '--env-file',
            'env/ticket.env',
            '-p',
            normal_project(),
            *file_args,
            *args,
        ],
        cwd=root / 'deploy',
        data=data,
        capture=capture,
        env=env,
    )


def _provision_ticket_env(root, existing=False):
    path = root / 'deploy/env/ticket.env'
    ignored(root, path)
    actual = read_env(path)
    if existing and not path.is_file():
        raise BootstrapError('Existing volumes require deploy/env/ticket.env')
    values = merge_defaults(actual, read_env(root / 'deploy/env/ticket.env.example'))
    for key, factory in (
        ('ZAMMAD_POSTGRES_PASSWORD', lambda: secrets.token_urlsafe(24)),
        ('TICKET_EVIDENCE_SIGNING_KEY', lambda: secrets.token_hex(32)),
    ):
        require_value(values, key, factory, existing_state=existing)
    if len(values['TICKET_EVIDENCE_SIGNING_KEY']) < 32:
        raise BootstrapError('Invalid TICKET_EVIDENCE_SIGNING_KEY; expected at least 32 characters')
    write_private(root, path, render(values))
    return values


def _restate_identity(root, core, fleet):
    def discover():
        logs = compose(root, 'logs', '--no-color', 'restate', capture=True).decode(errors='replace')
        keys = set(re.findall(r'publickeyv1_[A-Za-z0-9]+', logs))
        if len(keys) > 1:
            raise BootstrapError('Ambiguous Restate signing identity; inspect current cluster')
        return next(iter(keys), None)

    key = wait('Restate signing identity in server startup logs', discover)
    for name, values in (('core', core), ('fleet', fleet)):
        old = values.get('RESTATE_IDENTITY_KEYS')
        if old and old != key:
            raise BootstrapError(f'{name} Restate identity differs from normal cluster; reconcile manually')
    for name, values in (('core', core), ('fleet', fleet)):
        values['RESTATE_IDENTITY_KEYS'] = key
        write_private(root, root / f'deploy/env/{name}.env', render(values))


def _seed_zammad(root, ticket_env):
    compose(
        root,
        'up',
        '-d',
        '--wait',
        '--wait-timeout',
        '300',
        'zammad-postgres',
        'zammad-redis',
        'zammad-memcached',
        'zammad-railsserver',
        'zammad-scheduler',
        'zammad-websocket',
        'zammad-nginx',
    )

    def try_seed():
        output = compose(
            root,
            'exec',
            '-T',
            '-e',
            f"ARIMMS_EXISTING_ZAMMAD_TOKEN={ticket_env.get('ZAMMAD_API_TOKEN', '')}",
            'zammad-railsserver',
            'bundle',
            'exec',
            'rails',
            'runner',
            '-',
            data=ZAMMAD_SEED_RUBY.encode('utf-8'),
            capture=True,
        ).decode('utf-8', errors='replace')
        for line in output.splitlines():
            if line.startswith('ARIMMS_ZAMMAD_SEED='):
                return json.loads(line.split('=', 1)[1])
        raise BootstrapError('Zammad seed runner did not return expected output')

    seeded = wait('Zammad Rails readiness and Ticket seed', try_seed, seconds=180)
    ticket_env['ZAMMAD_EXPECTED_GROUP_ID'] = str(seeded['group_id'])
    ticket_env['ZAMMAD_SERVICE_USER_ID'] = str(seeded['service_user_id'])
    ticket_env['ZAMMAD_TICKET_CUSTOMER_ID'] = str(seeded['customer_id'])
    ticket_env['ZAMMAD_NON_HUMAN_USER_IDS'] = json.dumps(
        sorted({1, int(seeded['service_user_id']), int(seeded['customer_id'])})
    )
    ticket_env['ZAMMAD_API_TOKEN'] = seeded['api_token']
    write_private(root, root / 'deploy/env/ticket.env', render(ticket_env))
    return ticket_env


def _register_core_restate(admin):
    uri = 'http://core-backend:9080'
    discovered = wait(
        f'discovery {uri}',
        lambda: request(admin + '/deployments', {'uri': uri, 'dry_run': True, 'force': True}),
    )
    names = {s['name'] for s in discovered.get('services', [])}
    expected = CASCADE_CORE_RESTATE if 'AssetLifecycleCascadeWorkflow' in names else BASE_CORE_RESTATE
    register(admin, uri, expected)
    return expected


def _smoke(root, settings, expected_core_restate):
    base = 'http://127.0.0.1:' + settings['CORE_API_HOST_PORT']
    ca = (root / 'deploy' / settings['PKI_DIR'] / 'ca/fleet/root.crt').resolve()
    tls = ssl.create_default_context(cafile=str(ca))
    wait('Core readiness', lambda: request(base + '/health/ready'))
    wait(
        'Fleet TLS readiness',
        lambda: request('https://127.0.0.1:' + settings['FLEET_HTTP_HOST_PORT'] + '/health/ready', context=tls),
    )
    wait('Gateway health', lambda: request('http://127.0.0.1:' + settings['GATEWAY_HEALTH_PORT'] + '/'))
    wait('Grafana health', lambda: request('http://127.0.0.1:' + settings['GRAFANA_PORT'] + '/api/health'))
    compose(root, 'exec', '-T', 'mongodb', 'mongosh', '--quiet', '--eval', 'quit(db.hello().isWritablePrimary ? 0 : 1)')
    wait(
        'Private Zammad authenticated read',
        lambda: compose(
            root,
            'exec',
            '-T',
            'core-backend',
            '/nodejs/bin/node',
            '-e',
            (
                "fetch('http://zammad-nginx:8080/api/v1/users/me', "
                "{headers:{Authorization:'Token token=' + process.env.ZAMMAD_API_TOKEN}, "
                "redirect:'error', signal:AbortSignal.timeout(5000)})"
                ".then(async r => { if (!r.ok || (await r.json()).id !== Number(process.env.ZAMMAD_SERVICE_USER_ID)) throw Error(); })"
                ".catch(() => { console.error('Private Zammad authenticated read failed'); process.exitCode = 1; });"
            ),
        ) or True,
        seconds=60,
    )
    rows = compose(root, 'ps', '--format', 'json', capture=True).decode().strip()
    try:
        records = json.loads(rows)
        if isinstance(records, dict):
            records = [records]
    except ValueError:
        records = [json.loads(line) for line in rows.splitlines() if line.strip()]
    running = {r['Service'] for r in records if r.get('State') == 'running'}
    if not EXPECTED_RUNNING_SERVICES.issubset(running):
        missing = sorted(EXPECTED_RUNNING_SERVICES - running)
        raise BootstrapError(f'Ticket stack missing running services: {", ".join(missing)}')
    admin = 'http://127.0.0.1:' + settings['RESTATE_ADMIN_HOST_PORT']
    expected_restate = {
        'FleetIdentityLifecycle': False,
        'AgentReconciler': True,
        'BulkDeploymentWorkflow': True,
        **expected_core_restate,
    }
    for name, visibility in expected_restate.items():
        service = request(admin + '/services/' + name)
        if service.get('public') is not visibility:
            raise BootstrapError(f'Incorrect visibility for {name}')
    print('PASS: ticket + Zammad stack readiness and registration.')


def _run_ticket_stack(root, bootstrap_mod, pki_password_file=None):
    for tool in ('git', 'docker', 'openssl'):
        if not shutil.which(tool):
            raise BootstrapError(f'Missing prerequisite: {tool}')
    run(['docker', 'info'], capture=True)
    run(['docker', 'compose', 'version'], capture=True)
    for tool in (('pwsh', 'step') if os.name == 'nt' else ('bash', 'jq', 'step')):
        if not shutil.which(tool):
            raise BootstrapError(f'Missing prerequisite: {tool}; see install-tools scripts')

    lock = root / 'generated/.bootstrap.lock'
    ignored(root, lock)
    lock.parent.mkdir(exist_ok=True)
    try:
        lock.mkdir()
    except FileExistsError:
        raise BootstrapError('Bootstrap lock exists; verify no process is running before removing it') from None
    try:
        project = normal_project()
        volumes = run(
            ['docker', 'volume', 'ls', '--filter', 'label=com.docker.compose.project=' + project, '--format', '{{.Name}}'],
            capture=True,
        )
        volume_names = {line.strip() for line in volumes.decode(errors='replace').splitlines() if line.strip()}
        existing = bool(volume_names)
        ticket_existing = any(f'{project}_{name}' in volume_names for name in TICKET_VOLUMES)
        settings, core, fleet = provision(root, existing)
        bootstrap_mod.validate_build_contexts(root, settings)
        ticket_env = _provision_ticket_env(root, ticket_existing)
        print('PASS: environment, IAM, and Ticket provisioning')
        bootstrap_mod.pki(root, settings, pki_password_file, existing)
        bootstrap_mod.signing(root, settings, existing)
        print('PASS: PKI and signing material')

        compose(root, 'config', '--quiet')
        _seed_zammad(root, ticket_env)
        compose(root, 'up', '-d', '--wait', '--wait-timeout', '180', 'mongodb', 'restate', 'otel-gateway', 'prometheus', 'tempo', 'grafana')
        _restate_identity(root, core, fleet)
        compose(root, 'build', 'core-backend', 'fleet-manager')
        build_ingress(root, settings, 'ar-imms-local/otlp-ingress:slice02')
        compose(root, 'up', '-d', 'fleet-manager')
        for command in ('dist/app/commands/migrate-mongodb.js', 'dist/modules/iam/scripts/seed-initial-admin.js'):
            compose(
                root,
                'run',
                '--rm',
                '--no-deps',
                '-e',
                'RESTATE_HOST_ENABLED=false',
                '-e',
                'FLEET_UNLINK_API_ENABLED=false',
                '-e',
                'TICKET_API_ENABLED=false',
                'core-backend',
                '-e',
                f"delete process.env.FLEET_ENROLLMENT_EVENT_KEY;require('./{command}')",
            )
        compose(root, 'up', '-d', '--wait', '--wait-timeout', '180', 'core-backend', 'otlp-ingress')
        admin = 'http://127.0.0.1:' + settings['RESTATE_ADMIN_HOST_PORT']
        register(
            admin,
            'http://fleet-manager:9081',
            {'FleetIdentityLifecycle': False, 'AgentReconciler': True, 'BulkDeploymentWorkflow': True},
        )
        expected_core_restate = _register_core_restate(admin)
        _smoke(root, settings, expected_core_restate)
        print('READY: Core + Ticket http://localhost:' + settings['CORE_API_HOST_PORT'] + '/api/docs')
        print('Initial credential (fresh deployment only): deploy/env/core.env; change password on first login.')
    finally:
        lock.rmdir()


def setup(root, bootstrap_mod, pki_password_file=None):
    _run_ticket_stack(root, bootstrap_mod, pki_password_file=pki_password_file)


def up(root, bootstrap_mod, pki_password_file=None):
    _run_ticket_stack(root, bootstrap_mod, pki_password_file=pki_password_file)


def down(root, *_args, **_kwargs):
    compose(root, 'stop')
