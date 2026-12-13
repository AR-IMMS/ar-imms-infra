"""Project canonical dev configuration without changing application loaders."""
from pathlib import Path
from environment import BootstrapError, ignored, read_env, render, write_private


def configure_repo(root, repo):
    repo=Path(repo).resolve()
    settings=read_env(root/'deploy/.env')
    if not settings:
        raise BootstrapError('Run canonical bootstrap first')
    target=repo/'.env.local'
    if (repo/'src/platform/config/env.schema.ts').is_file():
        service=read_env(root/'deploy/env/core.env')
        keys=('IAM_JWT_PRIVATE_KEY','IAM_JWT_PUBLIC_KEY','IAM_BROWSER_CSRF_SECRET')
        projected={key:service[key] for key in keys}
        projected['MONGODB_URI']='mongodb://127.0.0.1:'+settings['MONGODB_HOST_PORT']+'/?directConnection=true'
        projected['MONGODB_DB_NAME']=settings['MONGODB_DB_NAME']
        projected['IAM_BROWSER_ALLOWED_ORIGINS']=settings['IAM_BROWSER_ALLOWED_ORIGINS']
        projected['NATS_URL']='nats://127.0.0.1:'+settings.get('NATS_HOST_PORT','4222')
    elif (repo/'internal/platform/config/config_enrollment.go').is_file():
        service=read_env(root/'deploy/env/fleet.env')
        projected={'FLEET_ENROLLMENT_ENCRYPTION_KEY':service['FLEET_ENROLLMENT_ENCRYPTION_KEY'],
                   'FLEET_MONGODB_URI':'mongodb://127.0.0.1:'+settings['MONGODB_HOST_PORT']+'/?directConnection=true',
                   'FLEET_MONGODB_DATABASE':settings['FLEET_MONGODB_DATABASE'],
                   'FLEET_NATS_URL':'nats://127.0.0.1:'+settings.get('NATS_HOST_PORT','4222')}
    else:
        print('No dotenv projection for this consumer; Agent uses its native CLI configuration.')
        return
    ignored(repo,target)
    values=read_env(target)
    for key,value in projected.items():
        old=values.get(key,'').replace('\\n','\n').strip()
        if old and old!=value.strip():
            raise BootstrapError(f'Local config conflict: {key}; reconcile .env.local before projection')
    values.update(projected)
    write_private(repo,target,render(values))
    print('PASS: local configuration projected; no native process started.')
