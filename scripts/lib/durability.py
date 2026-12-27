"""Isolated, non-destructive durability profile provisioning and orchestration."""
import base64
import os
import re
import secrets
import shutil
import ssl

from environment import (BootstrapError, generate_pem, ignored, merge_defaults,
                         public_der, public_pem, read_env, render, require_value,
                         run, validate_key, write_private)
from deployment import build_ingress, register, request, wait
from pki_reuse import validate_runtime_pki

PROJECT = 'ar-imms-durability'
SIGNING = 'generated/restate/durability/signing-key.pem'
IAM_PRIVATE = 'generated/iam/durability/iam-jwt-private.pem'
IAM_PUBLIC = 'generated/iam/durability/iam-jwt-public.pem'


def compose(root, *args, events=True, capture=False):
    # Never allow the caller's shell or Compose defaults to override isolation.
    env = {k: v for k, v in os.environ.items() if not k.startswith('COMPOSE_')}
    files = ['-f', 'compose.yaml', '-f', 'compose.local.yaml',
             '-f', 'compose.durability.yaml']
    if events:
        files += ['-f', 'compose.fleet-events.durability.yaml']
    for filename in files[1::2]:
        text = (root / 'deploy' / filename).read_text(encoding='utf-8')
        for key in re.findall(r'\$\{([A-Za-z_][A-Za-z0-9_]*)', text):
            env.pop(key, None)
    for key in read_env(root / 'deploy/env/durability.env'):
        env.pop(key, None)
    return run(['docker', 'compose', '--env-file', 'env/durability.env', '-p', PROJECT,
                *files, *args], cwd=root / 'deploy', capture=capture, env=env)


def _provision(root, existing):
    paths = [root / 'deploy/env/durability.env', root / 'deploy/env/core.durability.env',
             root / 'deploy/env/fleet.durability.env']
    for path in paths:
        ignored(root, path)
    if existing and not all(path.is_file() for path in paths):
        raise BootstrapError('Existing durability volumes require all original environment files')
    actual = [read_env(path) for path in paths]
    settings = merge_defaults(actual[0], {**read_env(root / 'deploy/.env.example'),
                                          **read_env(root / 'deploy/env/durability.env.example')})
    core = merge_defaults(actual[1], {**read_env(root / 'deploy/env/core.env.example'),
                                      **read_env(root / 'deploy/env/core.durability.env.example')})
    fleet = merge_defaults(actual[2], read_env(root / 'deploy/env/fleet.durability.env.example'))
    # These are explicit isolated resources, not caller-controlled paths.
    if settings.get('DURABILITY_SIGNING_KEY_FILE') != '../' + SIGNING:
        raise BootstrapError('Durability signing key must use the isolated canonical path')
    settings['RESTATE_SIGNING_KEY_FILE'] = settings['DURABILITY_SIGNING_KEY_FILE']
    if settings.get('PKI_DIR') != '../generated/pki-three':
        raise BootstrapError('Durability bootstrap requires the local three-CA PKI')
    for values, key, factory in [
        (settings, 'GRAFANA_ADMIN_PASSWORD', lambda: secrets.token_urlsafe(24)),
        (settings, 'IAM_BROWSER_CSRF_SECRET', lambda: secrets.token_urlsafe(32)),
        (core, 'IAM_BOOTSTRAP_PASSWORD', lambda: secrets.token_urlsafe(24)),
        (core, 'AGENT_ENROLLMENT_RECOVERY_KEY', lambda: base64.b64encode(secrets.token_bytes(32)).decode()),
        (fleet, 'FLEET_ENROLLMENT_ENCRYPTION_KEY', lambda: base64.b64encode(secrets.token_bytes(32)).decode()),
        (settings, 'FLEET_ENROLLMENT_EVENT_KEY', lambda: secrets.token_hex(32)),
        (settings, 'FLEET_OPERATION_SUBMISSION_KEY', lambda: secrets.token_hex(32)),
    ]:
        require_value(values, key, factory, existing)
    if len(settings['IAM_BROWSER_CSRF_SECRET']) < 32:
        raise BootstrapError('Invalid IAM_BROWSER_CSRF_SECRET')
    for values, key, kind in [(core, 'AGENT_ENROLLMENT_RECOVERY_KEY', 'base64'),
                              (fleet, 'FLEET_ENROLLMENT_ENCRYPTION_KEY', 'base64'),
                              (settings, 'FLEET_ENROLLMENT_EVENT_KEY', 'hex'),
                              (settings, 'FLEET_OPERATION_SUBMISSION_KEY', 'hex')]:
        validate_key(values[key], key, kind)
    if settings['FLEET_ENROLLMENT_EVENT_KEY'] == settings['FLEET_OPERATION_SUBMISSION_KEY']:
        raise BootstrapError('Event and operation keys must be distinct')
    core['IAM_BROWSER_CSRF_SECRET'] = settings['IAM_BROWSER_CSRF_SECRET']
    settings['IAM_BROWSER_ALLOWED_ORIGINS'] = actual[0].get('IAM_BROWSER_ALLOWED_ORIGINS') or 'http://localhost:38080,http://127.0.0.1:38080'
    core['IAM_BROWSER_ALLOWED_ORIGINS'] = settings['IAM_BROWSER_ALLOWED_ORIGINS']
    for values in (core, fleet):
        values.pop('FLEET_MANAGER_BASE_URL', None)
        values.pop('FLEET_MANAGER_GRPC_TARGET', None)
    for key in ('FLEET_CLIENT_CERTIFICATE', 'FLEET_CLIENT_KEY', 'FLEET_CA_CERTIFICATE'):
        if core.get(key):
            raise BootstrapError(f'Remove obsolete inline {key} after verifying mounted TLS material')
        core.pop(key, None)
    for key in ('FLEET_CA_CERTIFICATE_FILE', 'FLEET_CLIENT_CERTIFICATE_FILE', 'FLEET_CLIENT_KEY_FILE'):
        if not core.get(key):
            core.pop(key, None)

    private_path, public_path = root / IAM_PRIVATE, root / IAM_PUBLIC
    signing_path = root / SIGNING
    for path in (private_path, public_path, signing_path):
        ignored(root, path)
    private = core.get('IAM_JWT_PRIVATE_KEY', '').replace('\\n', '\n').encode()
    public = core.get('IAM_JWT_PUBLIC_KEY', '').replace('\\n', '\n').encode()
    if bool(private) != bool(public):
        raise BootstrapError('Incomplete durability IAM JWT pair')
    if private_path.exists():
        stored = private_path.read_bytes()
        if private and public_der(public_pem(private)) != public_der(public_pem(stored)):
            raise BootstrapError('Durability IAM environment and stored keys differ')
        private = stored
    if not private:
        if existing or public_path.exists():
            raise BootstrapError('Restore the durability IAM private key')
        private = generate_pem('RSA')
    derived = public_pem(private)
    if public and public_der(public) != public_der(derived):
        raise BootstrapError('Durability IAM JWT public key mismatch')
    if public_path.exists() and public_der(public_path.read_bytes()) != public_der(derived):
        raise BootstrapError('Durability stored IAM public key mismatch')
    if not signing_path.is_file():
        if existing:
            raise BootstrapError('Restore the durability Restate signing key')
        signing = generate_pem('ED25519')
    else:
        signing = signing_path.read_bytes()
    signing_public = public_pem(signing)
    signing_public_path = signing_path.with_name('signing-public.pem')
    ignored(root, signing_public_path)
    if signing_public_path.exists() and public_der(signing_public_path.read_bytes()) != public_der(signing_public):
        raise BootstrapError('Durability Restate signing public key mismatch')
    identity = settings.get('DURABILITY_RESTATE_IDENTITY_KEYS', '')
    if existing and not identity:
        raise BootstrapError('Restore the durability Restate identity')
    if identity and not re.fullmatch(r'publickeyv1_[A-Za-z0-9]+', identity):
        raise BootstrapError('Invalid durability Restate identity')
    core['IAM_JWT_PRIVATE_KEY'] = private.decode().strip()
    core['IAM_JWT_PUBLIC_KEY'] = derived.decode().strip()
    write_private(root, private_path, private)
    write_private(root, public_path, derived)
    write_private(root, signing_path, signing)
    write_private(root, signing_public_path, signing_public)
    for path, values in zip(paths, (settings, core, fleet)):
        write_private(root, path, render(values))
    return settings


def _pki(root, existing):
    target = root / 'generated/pki-three'
    password = root / 'generated/pki-root.pass'
    if target.exists():
        validate_runtime_pki(root, target)
        return
    if existing:
        raise BootstrapError('Restore local PKI before starting existing durability volumes')
    ignored(root, password)
    if not password.exists():
        write_private(root, password, secrets.token_urlsafe(32).encode())
    if os.name == 'nt':
        run(['pwsh', '-NoProfile', '-File', root / 'pki/provision.ps1', '-Topology', 'three', '-PasswordFile', password], cwd=root)
    else:
        run(['bash', root / 'pki/provision.sh', '--topology', 'three', '--password-file', password], cwd=root)


def _identity(root, settings):
    def discover():
        logs = compose(root, 'logs', '--no-color', 'restate', events=False, capture=True).decode(errors='replace')
        keys = set(re.findall(r'publickeyv1_[A-Za-z0-9]+', logs))
        if len(keys) > 1:
            raise BootstrapError('Ambiguous durability Restate signing identity')
        return next(iter(keys), None)
    key = wait('durability Restate signing identity', discover)
    old = settings.get('DURABILITY_RESTATE_IDENTITY_KEYS')
    if old and old != key:
        raise BootstrapError('Durability Restate identity changed; reconcile manually')
    settings['DURABILITY_RESTATE_IDENTITY_KEYS'] = key
    write_private(root, root / 'deploy/env/durability.env', render(settings))


def _start(root, settings):
    # The event overlay requires the discovered identity, so start Restate first.
    compose(root, 'config', '--quiet', events=False)
    compose(root, 'up', '-d', '--wait', '--wait-timeout', '180', 'mongodb', 'restate', 'otel-gateway', events=False)
    _identity(root, settings)
    compose(root, 'config', '--quiet')
    compose(root, 'build', 'core-backend', 'fleet-manager', 'fleet-durability-caller')
    build_ingress(root, settings, 'ar-imms-local/otlp-ingress:durability')
    compose(root, 'up', '-d', 'fleet-manager')
    for command in ('dist/app/commands/migrate-mongodb.js', 'dist/modules/iam/scripts/seed-initial-admin.js'):
        compose(root, 'run', '--rm', '--no-deps', '-e', 'RESTATE_HOST_ENABLED=false',
                '-e', 'FLEET_UNLINK_API_ENABLED=false', 'core-backend', '-e',
                f"delete process.env.FLEET_ENROLLMENT_EVENT_KEY;require('./{command}')")
    compose(root, 'up', '-d', '--wait', '--wait-timeout', '180', 'core-backend', 'otlp-ingress', 'fleet-durability-caller')
    admin = 'http://127.0.0.1:39070'
    register(admin, 'http://fleet-manager:9081', {'FleetIdentityLifecycle': False,
             'AgentReconciler': True, 'BulkDeploymentWorkflow': True})
    register(admin, 'http://core-backend:9080', {'FleetEnrollmentEvents': False, 'AgentUnlinkWorkflow': False,
             'FleetEnrollmentEventIngress': True, 'FleetOperationSubmission': True,
             'IncidentInvestigationIngress': True, 'IncidentInvestigationWorkflow': False,
             'SchedulingOrchestrationIngress': True, 'MaintenanceWindowWorkflow': False,
             'PmScheduleWorkflow': False, 'ProactiveSchedulingScanWorkflow': False})
    register(admin, 'http://fleet-durability-caller:19080', {'FleetLifecycleTest': True})
    tls = ssl.create_default_context(cafile=str(root / 'generated/pki-three/ca/fleet/root.crt'))
    wait('durability Core readiness', lambda: request('http://127.0.0.1:38080/health/ready'))
    wait('durability Fleet TLS readiness', lambda: request('https://127.0.0.1:38081/health/ready', context=tls))
    wait('durability gateway health', lambda: request('http://127.0.0.1:34133/'))
    compose(root, 'exec', '-T', 'mongodb', 'mongosh', '--quiet', '--eval', 'quit(db.hello().isWritablePrimary ? 0 : 1)')
    print('PASS: isolated durability readiness and registrations')


def setup(root):
    for tool in ('git', 'docker', 'openssl', 'pwsh' if os.name == 'nt' else 'bash', 'step'):
        if not shutil.which(tool):
            raise BootstrapError(f'Missing prerequisite: {tool}')
    if os.name != 'nt' and not shutil.which('jq'):
        raise BootstrapError('Missing prerequisite: jq')
    run(['docker', 'info'], capture=True)
    run(['docker', 'compose', 'version'], capture=True)
    lock = root / 'generated/.bootstrap.lock'
    ignored(root, lock)
    lock.parent.mkdir(parents=True, exist_ok=True)
    try:
        lock.mkdir()
    except FileExistsError:
        raise BootstrapError('Durability bootstrap lock exists; inspect before removing it') from None
    try:
        volumes = run(['docker', 'volume', 'ls', '--filter', f'label=com.docker.compose.project={PROJECT}',
                       '--format', '{{.Name}}'], capture=True)
        existing = bool(volumes.strip())
        settings = _provision(root, existing)
        _pki(root, existing)
        _start(root, settings)
    finally:
        lock.rmdir()

def up(root):
    setup(root)


def down(root):
    compose(root, 'stop', events=False)
