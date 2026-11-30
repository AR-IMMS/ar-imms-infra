#!/usr/bin/env python3
"""Same entrypoint in every consumer; pin shared infrastructure, never pull silently."""
import argparse
import subprocess
import sys
from pathlib import Path

URL='https://github.com/AR-IMMS/ar-imms-infra.git'
PATH='shared/infra'


def git(root,*args,optional=False):
    p=subprocess.run(['git','-C',str(root),*args],stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
    if p.returncode and not optional:
        raise RuntimeError('Git operation failed: '+args[0])
    return p.stdout.strip() if p.returncode==0 else ''


def setup(root, url=URL):
    canonical=root.parent/'ar-imms-infra'
    if not (canonical/'scripts/bootstrap.py').is_file():
        raise RuntimeError('Clone and prepare sibling ar-imms-infra first')
    revision=git(canonical,'rev-parse','HEAD')
    if git(canonical,'status','--porcelain','--untracked-files=no'):
        raise RuntimeError('Commit canonical Infra changes before pinning submodule')
    registered=git(root,'config','-f','.gitmodules','--get',f'submodule.{PATH}.path',optional=True)
    if registered:
        if registered!=PATH or git(root,'config','-f','.gitmodules','--get',f'submodule.{PATH}.url')!=url:
            raise RuntimeError('Submodule path or URL conflict')
        git(root,'submodule','update','--init','--recursive','--',PATH)
        if git(root/PATH,'rev-parse','HEAD')!=revision:
            raise RuntimeError('Pinned Infra revision differs from canonical; update deliberately')
    else:
        if (root/PATH).exists() or git(root,'ls-files','--',PATH):
            raise RuntimeError('Refusing to replace existing path '+PATH)
        # A fresh add uses remote default HEAD. If canonical differs, pin its already published SHA.
        git(root,'submodule','add','--',url,PATH)
        git(root/PATH,'checkout','--detach',revision)
        git(root,'add','.gitmodules',PATH)
    if git(root/PATH,'status','--porcelain','--untracked-files=no'):
        raise RuntimeError('Infra submodule has tracked modifications')
    return root/PATH


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--configure-local',action='store_true',help='Project canonical secrets into .env.local after bootstrap')
    args=parser.parse_args()
    root=Path(git(Path(__file__).resolve().parent,'rev-parse','--show-toplevel'))
    submodule=setup(root)
    if args.configure_local:
        subprocess.run([sys.executable,str(submodule/'scripts/bootstrap.py'),'--configure-repo',str(root)],check=True)
    print('PASS: shared/infra pinned; review and commit gitlink deliberately.')


if __name__=='__main__':
    try: main()
    except (RuntimeError,OSError,subprocess.CalledProcessError) as exc:
        print('Setup stopped: '+str(exc),file=sys.stderr)
        sys.exit(1)
