"""Strict dotenv handling and non-destructive local secret provisioning."""
import base64
import json
import os
import re
import secrets
import subprocess
import tempfile
from pathlib import Path


class BootstrapError(RuntimeError):
    pass


def run(args, cwd=None, data=None, capture=False, env=None):
    result = subprocess.run([str(x) for x in args], cwd=cwd, input=data,
                            stdout=subprocess.PIPE if capture else None,
                            stderr=subprocess.PIPE if capture else None, env=env)
    if result.returncode:
        raise BootstrapError(f"{Path(str(args[0])).name} command failed (exit {result.returncode})")
    return result.stdout if capture else b""


def ignored(root, path):
    relative = path.relative_to(root)
    if path.is_symlink() or any(p.is_symlink() for p in path.parents if p != root.parent):
        raise BootstrapError(f"Unsafe symbolic link: {relative}")
    if subprocess.run(['git', '-C', str(root), 'check-ignore', '-q', '--', str(relative)]).returncode:
        raise BootstrapError(f"Refusing to write unignored or tracked path: {relative}")


def protect(path, directory=False):
    if os.name == 'nt':
        sid = run(['whoami', '/user', '/fo', 'csv', '/nh'], capture=True).decode(errors='replace')
        match = re.search(r'S-1-[0-9-]+', sid)
        if not match:
            raise BootstrapError('Cannot determine current Windows SID')
        permission = '(OI)(CI)F' if directory else 'F'
        # Remove pre-existing explicit grants as well as inherited ACLs.
        run(['icacls', path, '/reset'], capture=True)
        run(['icacls', path, '/inheritance:r', '/grant:r', f'*{match[0]}:{permission}',
             f'*S-1-5-18:{permission}'], capture=True)
    else:
        path.chmod(0o700 if directory else 0o600)


def write_private(root, path, data):
    ignored(root, path)
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, name = tempfile.mkstemp(prefix='.bootstrap-', dir=path.parent)
    tmp = Path(name)
    try:
        protect(tmp)
        with os.fdopen(fd, 'wb') as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(tmp, path)
    finally:
        tmp.unlink(missing_ok=True)


def read_env(path):
    """Accept the project's single-line dotenv format; reject ambiguous input."""
    values = {}
    if not path.exists():
        return values
    for number, line in enumerate(path.read_text(encoding='utf-8-sig').splitlines(), 1):
        line = line.strip()
        if not line or line.startswith('#'):
            continue
        match = re.fullmatch(r'([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)', line)
        if not match or match[1] in values:
            raise BootstrapError(f"Invalid or duplicate dotenv entry: {path.name}:{number}")
        key, raw = match.groups()
        if raw.startswith('"'):
            try:
                value = json.loads(raw)
            except ValueError:
                raise BootstrapError(f"Unsupported quoted dotenv entry: {path.name}:{number}") from None
        elif raw.startswith("'"):
            if len(raw) < 2 or not raw.endswith("'"):
                raise BootstrapError(f"Unsupported dotenv entry: {path.name}:{number}")
            value = raw[1:-1]
        else:
            value = re.split(r'\s+#', raw, maxsplit=1)[0].rstrip()
        if not isinstance(value, str) or '\x00' in value or '$' in value:
            raise BootstrapError(f"Unsupported dotenv value: {key}; use literal values without $ interpolation")
        values[key] = value
    return values


def render(values):
    return ('# Managed by Infra bootstrap; never commit.\n' + ''.join(
        f'{key}={json.dumps(value, ensure_ascii=False)}\n' for key, value in values.items())).encode()


def merge_defaults(actual, defaults):
    return {**defaults, **actual}


def require_value(values, key, generate, existing_state=False):
    if not values.get(key):
        if existing_state:
            raise BootstrapError(f"Existing state but missing {key}; restore the original value")
        values[key] = generate()
    return values[key]


def validate_key(value, key, kind):
    try:
        decoded = bytes.fromhex(value) if kind == 'hex' else base64.b64decode(value, validate=True)
        if len(decoded) != 32 or (kind == 'hex' and not re.fullmatch('[0-9a-fA-F]{64}', value)):
            raise ValueError()
    except ValueError:
        raise BootstrapError(f"Invalid {key}; expected 32-byte {kind} key") from None


def shared_key(core, fleet, existing_state=False):
    key = 'FLEET_ENROLLMENT_EVENT_KEY'
    a, b = core.get(key), fleet.get(key)
    if a and b and a != b:
        raise BootstrapError(f"Conflicting {key} in Core and Fleet")
    if existing_state and not (a or b):
        raise BootstrapError(f"Existing state but missing {key}; restore the original value")
    value = a or b or secrets.token_hex(32)
    validate_key(value, key, 'hex')
    core[key] = fleet[key] = value


def generate_pem(algorithm):
    args = ['openssl', 'genpkey', '-algorithm', algorithm]
    if algorithm == 'RSA':
        args += ['-pkeyopt', 'rsa_keygen_bits:2048']
    return run(args, capture=True)


def public_pem(private):
    return run(['openssl', 'pkey', '-passin', 'pass:', '-pubout'], data=private, capture=True)


def public_der(public):
    """Compare key identity independently of PEM formatting and line endings."""
    return run(['openssl', 'pkey', '-pubin', '-outform', 'DER'],
               data=public, capture=True)


def iam_keys(root, core, existing_state):
    private_path = root / 'generated/iam/iam-jwt-private.pem'
    public_path = root / 'generated/iam/iam-jwt-public.pem'
    ignored(root,private_path)
    ignored(root,public_path)
    private = core.get('IAM_JWT_PRIVATE_KEY', '').replace('\\n', '\n').encode()
    public = core.get('IAM_JWT_PUBLIC_KEY', '').replace('\\n', '\n').encode()
    if bool(private) != bool(public):
        raise BootstrapError('Incomplete existing IAM JWT pair')
    if private_path.exists():
        stored = private_path.read_bytes()
        if private and public_der(public_pem(private)) != public_der(public_pem(stored)):
            raise BootstrapError('IAM generated and env keys disagree')
        private = stored
    if not private:
        if existing_state or public_path.exists():
            raise BootstrapError('Restore existing IAM private key before bootstrap')
        private = generate_pem('RSA')
    derived = public_pem(private)
    if public and public_der(public) != public_der(derived):
        raise BootstrapError('IAM JWT public key does not match private key')
    if public_path.exists() and public_der(public_path.read_bytes()) != public_der(derived):
        raise BootstrapError('IAM generated public key mismatch')
    write_private(root, private_path, private)
    write_private(root, public_path, derived)
    core['IAM_JWT_PRIVATE_KEY'] = private.decode().strip()
    core['IAM_JWT_PUBLIC_KEY'] = derived.decode().strip()


def provision(root, existing_state=False):
    paths = [root / 'deploy/.env', root / 'deploy/env/core.env', root / 'deploy/env/fleet.env']
    for path in paths:
        ignored(root, path)
    actual = [read_env(p) for p in paths]
    if existing_state and not all(p.exists() for p in paths):
        raise BootstrapError('Existing volumes require all original environment files')
    settings, core, fleet = [merge_defaults(a, read_env(Path(str(p)+'.example'))) for p,a in zip(paths,actual)]
    if any(settings.get(key,'').endswith('_test') for key in ('MONGODB_DB_NAME','FLEET_MONGODB_DATABASE')):
        raise BootstrapError('Normal bootstrap refuses test databases')
    if settings.get('RESTATE_ADMIN_HOST_PORT')=='39070' or settings.get('RESTATE_INGRESS_HOST_PORT')=='38000':
        raise BootstrapError('Normal bootstrap refuses durability Restate ports')
    # Never inherit example passwords as deployment secrets.
    for values, key, index in [(settings,'GRAFANA_ADMIN_PASSWORD',0),(core,'IAM_BOOTSTRAP_PASSWORD',1)]:
        if not actual[index].get(key):
            values[key] = ''
        require_value(values,key,lambda: secrets.token_urlsafe(24),existing_state)
    csrf = settings.get('IAM_BROWSER_CSRF_SECRET') or core.get('IAM_BROWSER_CSRF_SECRET')
    if settings.get('IAM_BROWSER_CSRF_SECRET') and core.get('IAM_BROWSER_CSRF_SECRET') and settings['IAM_BROWSER_CSRF_SECRET'] != core['IAM_BROWSER_CSRF_SECRET']:
        raise BootstrapError('Conflicting IAM_BROWSER_CSRF_SECRET')
    if not csrf and existing_state:
        raise BootstrapError('Restore original IAM_BROWSER_CSRF_SECRET')
    csrf = csrf or secrets.token_urlsafe(32)
    if len(csrf) < 32:
        raise BootstrapError('Invalid IAM_BROWSER_CSRF_SECRET')
    settings['IAM_BROWSER_CSRF_SECRET'] = core['IAM_BROWSER_CSRF_SECRET'] = csrf
    webhook_token = settings.get('MONITORING_GRAFANA_WEBHOOK_TOKEN') or core.get('MONITORING_GRAFANA_WEBHOOK_TOKEN')
    if (
        settings.get('MONITORING_GRAFANA_WEBHOOK_TOKEN')
        and core.get('MONITORING_GRAFANA_WEBHOOK_TOKEN')
        and settings['MONITORING_GRAFANA_WEBHOOK_TOKEN'] != core['MONITORING_GRAFANA_WEBHOOK_TOKEN']
    ):
        raise BootstrapError('Conflicting MONITORING_GRAFANA_WEBHOOK_TOKEN')
    webhook_token = webhook_token or secrets.token_urlsafe(32)
    if len(webhook_token) < 16:
        raise BootstrapError('Invalid MONITORING_GRAFANA_WEBHOOK_TOKEN')
    settings['MONITORING_GRAFANA_WEBHOOK_TOKEN'] = core['MONITORING_GRAFANA_WEBHOOK_TOKEN'] = webhook_token
    for values,key in [(fleet,'FLEET_ENROLLMENT_ENCRYPTION_KEY'),(core,'AGENT_ENROLLMENT_RECOVERY_KEY')]:
        validate_key(require_value(values,key,lambda:base64.b64encode(secrets.token_bytes(32)).decode(),existing_state),key,'base64')
    shared_key(core,fleet,existing_state)
    operation = require_value(core,'FLEET_OPERATION_SUBMISSION_KEY',lambda:secrets.token_hex(32),existing_state)
    validate_key(operation,'FLEET_OPERATION_SUBMISSION_KEY','hex')
    if operation == core['FLEET_ENROLLMENT_EVENT_KEY']:
        raise BootstrapError('Event and operation keys must be distinct')
    iam_keys(root,core,existing_state)
    settings['IAM_BROWSER_ALLOWED_ORIGINS'] = settings.get('IAM_BROWSER_ALLOWED_ORIGINS') or core.get('IAM_BROWSER_ALLOWED_ORIGINS') or 'http://localhost:3000,http://127.0.0.1:3000,http://localhost:18080,http://127.0.0.1:18080'
    core['IAM_BROWSER_ALLOWED_ORIGINS'] = settings['IAM_BROWSER_ALLOWED_ORIGINS']
    settings['RESTATE_SIGNING_KEY_FILE'] = settings.get('RESTATE_SIGNING_KEY_FILE') or '../generated/restate/signing-key.pem'
    # Compose owns these values; blank optional settings would otherwise fail Zod.
    for key in ('FLEET_CLIENT_CERTIFICATE','FLEET_CLIENT_KEY','FLEET_CA_CERTIFICATE'):
        if core.get(key):
            raise BootstrapError(f'Remove obsolete inline {key} from deployment env after verifying mounted TLS material')
        core.pop(key,None)
    # G01.2 clean cutover: Compose owns the private gRPC target.
    # Remove obsolete transport settings, never credential or signing material.
    for values in (settings, core):
        values.pop('FLEET_MANAGER_BASE_URL', None)
        values.pop('FLEET_MANAGER_GRPC_TARGET', None)
    for key in ['FLEET_CA_CERTIFICATE_FILE','FLEET_CLIENT_CERTIFICATE_FILE','FLEET_CLIENT_KEY_FILE']:
        if not core.get(key):
            core.pop(key,None)
    for path,values in zip(paths,[settings,core,fleet]):
        write_private(root,path,render(values))

    sre_path = root / 'deploy/env/sre-agent.env'
    ignored(root, sre_path)
    sre_actual = read_env(sre_path)
    sre_env = merge_defaults(sre_actual, read_env(Path(str(sre_path) + '.example')))

    settings['SRE_AGENT_BUILD_CONTEXT'] = settings.get('SRE_AGENT_BUILD_CONTEXT') or '../../ar-imms-data-platform'
    auto_inv = core.get('INCIDENT_AUTO_INVESTIGATION_ENABLED') or settings.get('INCIDENT_AUTO_INVESTIGATION_ENABLED') or 'true'
    settings['INCIDENT_AUTO_INVESTIGATION_ENABLED'] = core['INCIDENT_AUTO_INVESTIGATION_ENABLED'] = auto_inv

    sre_cb_token = (
        settings.get('MONITORING_SRE_AGENT_TOKEN')
        or core.get('MONITORING_SRE_AGENT_TOKEN')
        or sre_env.get('MONITORING_SRE_AGENT_TOKEN')
    )
    if (
        core.get('MONITORING_SRE_AGENT_TOKEN')
        and sre_env.get('MONITORING_SRE_AGENT_TOKEN')
        and core['MONITORING_SRE_AGENT_TOKEN'] != sre_env['MONITORING_SRE_AGENT_TOKEN']
    ):
        raise BootstrapError('Conflicting MONITORING_SRE_AGENT_TOKEN')
    sre_cb_token = sre_cb_token or secrets.token_urlsafe(32)
    if len(sre_cb_token) < 16:
        raise BootstrapError('Invalid MONITORING_SRE_AGENT_TOKEN')
    settings['MONITORING_SRE_AGENT_TOKEN'] = core['MONITORING_SRE_AGENT_TOKEN'] = sre_env['MONITORING_SRE_AGENT_TOKEN'] = sre_cb_token

    dispatch_token = (
        settings.get('SRE_AGENT_DISPATCH_TOKEN')
        or core.get('SRE_AGENT_DISPATCH_TOKEN')
        or sre_env.get('SRE_AGENT_DISPATCH_TOKEN')
    )
    if (
        core.get('SRE_AGENT_DISPATCH_TOKEN')
        and sre_env.get('SRE_AGENT_DISPATCH_TOKEN')
        and core['SRE_AGENT_DISPATCH_TOKEN'] != sre_env['SRE_AGENT_DISPATCH_TOKEN']
    ):
        raise BootstrapError('Conflicting SRE_AGENT_DISPATCH_TOKEN')
    dispatch_token = dispatch_token or secrets.token_urlsafe(32)
    if len(dispatch_token) < 16:
        raise BootstrapError('Invalid SRE_AGENT_DISPATCH_TOKEN')
    settings['SRE_AGENT_DISPATCH_TOKEN'] = core['SRE_AGENT_DISPATCH_TOKEN'] = sre_env['SRE_AGENT_DISPATCH_TOKEN'] = dispatch_token

    inv_sub_key = settings.get('INCIDENT_INVESTIGATION_SUBMISSION_KEY') or core.get('INCIDENT_INVESTIGATION_SUBMISSION_KEY')
    inv_sub_key = inv_sub_key or secrets.token_urlsafe(32)
    if len(inv_sub_key) < 32:
        raise BootstrapError('Invalid INCIDENT_INVESTIGATION_SUBMISSION_KEY')
    settings['INCIDENT_INVESTIGATION_SUBMISSION_KEY'] = core['INCIDENT_INVESTIGATION_SUBMISSION_KEY'] = inv_sub_key

    sre_env['GEMINI_MODEL'] = 'gemini-2.5-flash'
    sre_env['SRE_AGENT_LLM_PROVIDER'] = sre_env.get('SRE_AGENT_LLM_PROVIDER') or 'gemini'
    sre_env['GEMINI_API_KEY'] = sre_actual.get('GEMINI_API_KEY', sre_env.get('GEMINI_API_KEY', ''))

    for path, values in zip([*paths, sre_path], [settings, core, fleet, sre_env]):
        write_private(root, path, render(values))
    return settings, core, fleet
