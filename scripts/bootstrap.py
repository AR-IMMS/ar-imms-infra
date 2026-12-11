#!/usr/bin/env python3
"""Single local bootstrap entrypoint for Windows and Ubuntu."""
import argparse
import os
import re
import secrets
import shutil
import sys
import types
from pathlib import Path

sys.path.insert(0,str(Path(__file__).resolve().parent/'lib'))
from environment import BootstrapError, ignored, protect, provision, run, write_private, generate_pem, public_pem, read_env
from deployment import compose, start, smoke, frontend_smoke, normal_project
from consumer import configure_repo
from pki_reuse import validate_runtime_pki

HERE=Path(__file__).resolve().parents[1]


def canonical():
    parent=HERE.parent
    if HERE.name=='infra' and parent.name=='shared':
        parent=parent.parent.parent
    root=parent/'ar-imms-infra'
    if not (root/'deploy/compose.bootstrap.yaml').is_file():
        raise BootstrapError('Canonical sibling ar-imms-infra checkout with E02 is required')
    if HERE!=root:
        if run(['git','rev-parse','HEAD'],cwd=HERE,capture=True)!=run(['git','rev-parse','HEAD'],cwd=root,capture=True):
            raise BootstrapError('Infra submodule and canonical checkout revisions differ')
    return root


def pki(root, settings, password, existing):
    target=(root/'deploy'/settings['PKI_DIR']).resolve()
    if target != root/'generated/pki-three':
        raise BootstrapError('Bootstrap supports the canonical three-CA directory only')
    path=Path(password).expanduser().resolve() if password else root/'generated/pki-root.pass'
    if not path.exists():
        if password:
            raise BootstrapError('Explicit CA password file does not exist')
        if target.exists():
            validate_runtime_pki(root, target)
            return
        if existing:
            raise BootstrapError('Restore existing PKI before starting existing deployment')
        write_private(root,path,secrets.token_urlsafe(32).encode())
    if os.name=='nt':
        run(['pwsh','-NoProfile','-File',root/'pki/provision.ps1','-Topology','three','-PasswordFile',path],cwd=root)
    else:
        run(['bash',root/'pki/provision.sh','--topology','three','--password-file',path],cwd=root)


def signing(root, settings, existing):
    path=(root/'deploy'/settings['RESTATE_SIGNING_KEY_FILE']).resolve()
    if path != root/'generated/restate/signing-key.pem':
        raise BootstrapError('Normal signing key must use generated/restate/signing-key.pem')
    if not path.exists():
        if existing: raise BootstrapError('Restore original normal Restate signing key')
        write_private(root,path,generate_pem('ED25519'))
    ignored(root,path)
    public=public_pem(path.read_bytes())
    write_private(root,path.with_name('signing-public.pem'),public)


def validate_build_contexts(root, settings):
    for key in ('CORE_BUILD_CONTEXT', 'FLEET_BUILD_CONTEXT'):
        if not (root / 'deploy' / settings[key]).is_dir():
            raise BootstrapError(f'Missing sibling build context: {key}')
    context = settings['INGRESS_BUILD_CONTEXT']
    if context.startswith('https://'):
        if not re.fullmatch(r'https://[^/@\s:?#]+(?::\d+)?/[^?#\s]+\.git#[0-9a-fA-F]{40}', context):
            raise BootstrapError('INGRESS_BUILD_CONTEXT remote must be an HTTPS Git URL pinned to a full commit SHA')
    elif not (root / 'deploy' / context / 'infra/observability/otlp-ingress/Dockerfile').is_file():
        raise BootstrapError('Missing ingress Dockerfile in INGRESS_BUILD_CONTEXT')


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action',nargs='?',choices=('setup','up','down'),default='setup')
    parser.add_argument('--profile',choices=('normal','durability','ticket'),default='normal')
    parser.add_argument('--pki-password-file',help='Original password file for existing PKI')
    parser.add_argument('--verify-only',action='store_true')
    parser.add_argument('--frontend-smoke',action='store_true',help='Prompt for an existing admin and test authenticated list APIs')
    parser.add_argument('--configure-repo',type=Path,help='Project existing canonical configuration into a consumer .env.local')
    args=parser.parse_args()
    if args.profile == 'durability' or args.action == 'down':
        if args.pki_password_file or args.verify_only or args.frontend_smoke or args.configure_repo:
            parser.error('bootstrap options are only available for normal/ticket setup or up')
    if args.profile == 'ticket' and (args.verify_only or args.frontend_smoke or args.configure_repo):
        parser.error('--verify-only, --frontend-smoke, and --configure-repo are only available for normal profile')
    root=canonical()
    if args.profile == 'durability':
        import durability
        getattr(durability,args.action)(root)
        return
    if args.profile == 'ticket':
        import ticket
        if args.action == 'down':
            ticket.down(root)
        else:
            helpers = types.SimpleNamespace(
                validate_build_contexts=validate_build_contexts,
                pki=pki,
                signing=signing,
            )
            getattr(ticket,args.action)(root, helpers, pki_password_file=args.pki_password_file)
        return
    if args.action == 'down':
        compose(root,'stop')
        return
    if args.configure_repo:
        configure_repo(root,args.configure_repo);return
    for tool in ('git','docker','openssl'):
        if not shutil.which(tool):raise BootstrapError(f'Missing prerequisite: {tool}')
    run(['docker','info'],capture=True)
    run(['docker','compose','version'],capture=True)
    # Refuse concurrent bootstrap. A stale lock after abrupt termination requires operator inspection.
    lock=root/'generated/.bootstrap.lock'
    ignored(root,lock)
    lock.parent.mkdir(exist_ok=True)
    try: lock.mkdir()
    except FileExistsError: raise BootstrapError('Bootstrap lock exists; verify no process is running before removing it') from None
    try:
        if args.verify_only:
            settings=read_env(root/'deploy/.env')
            smoke(root,settings)
            if args.frontend_smoke: frontend_smoke(settings)
            return
        for tool in (('pwsh','step') if os.name=='nt' else ('bash','jq','step')):
            if not shutil.which(tool):raise BootstrapError(f'Missing prerequisite: {tool}; see install-tools scripts')
        volumes=run(['docker','volume','ls','--filter','label=com.docker.compose.project='+normal_project(),'--format','{{.Name}}'],capture=True)
        existing=bool(volumes.strip())
        settings,core,fleet=provision(root,existing)
        validate_build_contexts(root, settings)
        print('PASS: environment and IAM key provisioning')
        pki(root,settings,args.pki_password_file,existing)
        signing(root,settings,existing)
        print('PASS: PKI and signing material')
        start(root,settings,core,fleet)
        if args.frontend_smoke: frontend_smoke(settings)
        print('READY: Core http://localhost:'+settings['CORE_API_HOST_PORT']+'/api/docs')
        print('Initial credential (fresh deployment only): deploy/env/core.env; change password on first login.')
    finally:
        lock.rmdir()


if __name__=='__main__':
    try: main()
    except (BootstrapError,OSError,KeyError,ValueError) as exc:
        print(f'Bootstrap stopped: {exc if isinstance(exc,BootstrapError) else type(exc).__name__}',file=sys.stderr)
        sys.exit(1)
