"""Normal-stack orchestration. No destructive Docker commands or forced registration."""
import getpass
import json
import os
import re
import ssl
import time
import urllib.error
import urllib.request
from pathlib import Path

from environment import BootstrapError, run, write_private, read_env, render


def normal_project():
    name = os.environ.get('COMPOSE_PROJECT_NAME', 'ar-imms')
    if not re.fullmatch(r'[a-z0-9][a-z0-9_-]*', name) or name == 'ar-imms-durability':
        raise BootstrapError('Invalid normal Compose project name')
    return name


def compose(root, *args, capture=False):
    env = {k:v for k,v in os.environ.items() if not k.startswith('COMPOSE_')}
    # Shell variables must not silently override the canonical dotenv file.
    for name in read_env(root / 'deploy/.env'):
        env.pop(name, None)
    return run(['docker','compose','--env-file','.env','-p',normal_project(),'-f','compose.yaml',
                '-f','compose.local.yaml','-f','compose.bootstrap.yaml',*args],
               cwd=root/'deploy',capture=capture,env=env)


def request(url, body=None, context=None, token=None, missing=False):
    headers = {'Content-Type':'application/json'}
    if token:
        headers['Authorization'] = 'Bearer ' + token
    req = urllib.request.Request(url, data=None if body is None else json.dumps(body).encode(),headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=5, context=context) as response:
            data = response.read(2_000_000)
            try:
                return json.loads(data)
            except ValueError:
                return data.decode(errors='replace')
    except urllib.error.HTTPError as error:
        if missing and error.code == 404:
            return None
        raise BootstrapError(f'HTTP {error.code}: {url}') from None
    except (OSError, urllib.error.URLError):
        raise BootstrapError(f'Endpoint unavailable: {url}') from None


def wait(label, fn, seconds=120):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        try:
            result = fn()
            if result is not None and result is not False:
                return result
        except BootstrapError:
            pass
        time.sleep(2)
    raise BootstrapError(f'Timed out: {label}')


def restate_identity(root, core, _fleet=None):
    def discover():
        logs = compose(root,'logs','--no-color','restate',capture=True).decode(errors='replace')
        keys = set(re.findall(r'publickeyv1_[A-Za-z0-9]+',logs))
        if len(keys)>1:
            raise BootstrapError('Ambiguous Restate signing identity; inspect current cluster')
        return next(iter(keys),None)
    key = wait('Restate signing identity in server startup logs',discover)
    old=core.get('RESTATE_IDENTITY_KEYS')
    if old and old != key:
        raise BootstrapError('core Restate identity differs from normal cluster; reconcile manually')
    core['RESTATE_IDENTITY_KEYS']=key
    write_private(root,root/'deploy/env/core.env',render(core))


def register(admin, uri, expected):
    """Register fresh URI without force; check actual visibility and handler discovery."""
    discovered = wait(f'discovery {uri}',lambda:request(admin+'/deployments',{'uri':uri,'dry_run':True,'force':True}))
    services = discovered.get('services',[])
    actual = {s['name']:s.get('public') for s in services}
    if actual != expected:
        raise BootstrapError(f'Unexpected Restate definitions at {uri}')
    existing = {name:request(admin+'/services/'+name,missing=True) for name in expected}
    if any(existing.values()) and not all(existing.values()):
        raise BootstrapError(f'Partial Restate registration at {uri}; reconcile explicitly')
    # Restate's normal registration is idempotent by URI. Never force a replacement.
    if not any(existing.values()):
        request(admin+'/deployments',{'uri':uri})
    for name, visibility in expected.items():
        service=request(admin+'/services/'+name)
        if service.get('public') is not visibility:
            raise BootstrapError(f'Incorrect visibility for {name}')
        deployed = request(admin+'/deployments/'+service['deployment_id'])
        endpoint=deployed.get('endpoint') or {}
        if deployed.get('uri','').rstrip('/') != uri and (not isinstance(endpoint,dict) or endpoint.get('uri','').rstrip('/') != uri):
            raise BootstrapError(f'Unexpected registered URI for {name}; inspect Restate Admin')
        wanted=next(s for s in services if s['name']==name)
        if {h['name'] for h in service.get('handlers',[])} != {h['name'] for h in wanted.get('handlers',[])}:
            raise BootstrapError(f'Handler contract changed for {name}; explicit upgrade required')


def build_ingress(root, settings, image):
    context = settings['INGRESS_BUILD_CONTEXT']
    dockerfile = 'infra/observability/otlp-ingress/Dockerfile'
    if not context.startswith('https://'):
        context = str((root / 'deploy' / context).resolve())
        dockerfile = str(Path(context) / dockerfile)
    run(['docker', 'build', '-t', image, '-f', dockerfile, context], cwd=root / 'deploy')


def start(root, settings, core, fleet):
    compose(root,'config','--quiet')
    compose(root,'up','-d','--wait','--wait-timeout','180','mongodb','nats','restate','otel-gateway','prometheus','tempo','grafana','minio','qdrant')
    restate_identity(root,core,fleet)
    compose(root,'build','core-backend','fleet-manager','sre-agent')
    build_ingress(root, settings, 'ar-imms-local/otlp-ingress:slice02')
    compose(root,'up','-d','fleet-manager')
    for command in ('dist/app/commands/migrate-mongodb.js', 'dist/modules/iam/scripts/seed-initial-admin.js'):
        compose(root,'run','--rm','--no-deps','-e','RESTATE_HOST_ENABLED=false',
                '-e','INCIDENT_AUTO_INVESTIGATION_ENABLED=false',
                'core-backend','-e',f"require('./{command}')")
    compose(root,'up','-d','--wait','--wait-timeout','180','core-backend','otlp-ingress','sre-agent')
    admin='http://127.0.0.1:'+settings['RESTATE_ADMIN_HOST_PORT']
    register(admin,'http://core-backend:9080',{
        'IncidentInvestigationIngress':True,
        'IncidentInvestigationWorkflow':False,
        'SchedulingOrchestrationIngress':True,
        'MaintenanceWindowWorkflow':False,
        'PmScheduleWorkflow':False,
        'ProactiveSchedulingScanWorkflow':False,
    })
    from grafana_alerting import seed_grafana_alert_rules
    seed_grafana_alert_rules(root, settings)
    smoke(root,settings)


def smoke(root, settings):
    base='http://127.0.0.1:'+settings['CORE_API_HOST_PORT']
    ca=(root/'deploy'/settings['PKI_DIR']/'ca/fleet/root.crt').resolve()
    tls=ssl.create_default_context(cafile=str(ca))
    wait('Core readiness',lambda:request(base+'/health/ready'))
    wait('Fleet TLS readiness',lambda:request('https://127.0.0.1:'+settings['FLEET_HTTP_HOST_PORT']+'/health/ready',context=tls))
    wait('NATS health',lambda:request('http://127.0.0.1:'+settings.get('NATS_MONITOR_HOST_PORT','8222')+'/healthz'))
    wait('Gateway health',lambda:request('http://127.0.0.1:'+settings['GATEWAY_HEALTH_PORT']+'/'))
    wait('Grafana health',lambda:request('http://127.0.0.1:'+settings['GRAFANA_PORT']+'/api/health'))
    compose(root,'exec','-T','mongodb','mongosh','--quiet','--eval','quit(db.hello().isWritablePrimary ? 0 : 1)')
    # Prometheus/Tempo are not exposed on host in this stack. Check running state, not pretend telemetry is verified.
    rows=compose(root,'ps','--format','json',capture=True).decode().strip()
    try:
        records=json.loads(rows)
        if isinstance(records,dict): records=[records]
    except ValueError:
        records=[json.loads(line) for line in rows.splitlines() if line.strip()]
    running={r['Service'] for r in records if r.get('State')=='running'}
    expected={'mongodb','nats','restate','otel-gateway','prometheus','tempo','grafana','fleet-manager','core-backend','otlp-ingress','sre-agent','minio','qdrant'}
    if not expected.issubset(running):
        raise BootstrapError('Normal stack service inventory differs from expected running services')
    admin='http://127.0.0.1:'+settings['RESTATE_ADMIN_HOST_PORT']
    for name,visibility in {
        'IncidentInvestigationIngress':True,
        'IncidentInvestigationWorkflow':False,
        'SchedulingOrchestrationIngress':True,
        'MaintenanceWindowWorkflow':False,
        'PmScheduleWorkflow':False,
        'ProactiveSchedulingScanWorkflow':False,
    }.items():
        service=request(admin+'/services/'+name)
        if service.get('public') is not visibility:
            raise BootstrapError(f'Incorrect visibility for {name}')
    print('PASS: normal stack readiness and registration; native Agent telemetry is not part of this smoke.')


def frontend_smoke(settings):
    """Use a human credential interactively; no mutations other than a login session."""
    base='http://127.0.0.1:'+settings['CORE_API_HOST_PORT']+'/api/v1'
    identifier=input('Admin username or email: ').strip()
    password=getpass.getpass('Admin password: ')
    auth=request(base+'/auth/login',{'identifier':identifier,'password':password})['data']
    if auth.get('must_change_password'):
        raise BootstrapError('Change the initial password using Core IAM, then rerun --verify-only --frontend-smoke')
    token=auth['access_token']
    for path in ('fleet/agents?limit=1','fleet/asset-associations?limit=1'):
        result=request(base+'/'+path,token=token)
        if not isinstance(result.get('data'),list) or result.get('pagination',{}).get('type')!='cursor':
            raise BootstrapError('Unexpected Fleet API envelope: '+path)
    print('PASS: authenticated frontend Fleet read smoke (no enroll/unlink mutation).')
