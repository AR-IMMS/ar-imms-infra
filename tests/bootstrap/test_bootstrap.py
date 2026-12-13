"""Local unit/integration tests using temporary Git repositories and real OpenSSL."""
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT=Path(__file__).resolve().parents[2]
sys.path.insert(0,str(ROOT/'scripts/lib'))
from environment import BootstrapError, provision, read_env, write_private, render, validate_key
from deployment import register
from consumer import configure_repo


def init(path):
    path.mkdir(parents=True,exist_ok=True)
    subprocess.run(['git','init','-q',str(path)],check=True)


class ProvisionTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.root=Path(self.temp.name)/'infra'
        init(self.root)
        (self.root/'.gitignore').write_text('/generated/\n/deploy/.env\n/deploy/env/*.env\n')
        shutil.copytree(ROOT/'deploy',self.root/'deploy',ignore=shutil.ignore_patterns('.env','*.env'))

    def tearDown(self): self.temp.cleanup()

    def test_fresh_and_repeat_preserve_secrets(self):
        first=provision(self.root); second=provision(self.root,True)
        self.assertEqual(first,second)
        self.assertNotIn('FLEET_ENROLLMENT_EVENT_KEY',first[1])
        self.assertNotIn('FLEET_OPERATION_SUBMISSION_KEY',first[1])
        self.assertNotIn('FLEET_ENROLLMENT_EVENT_KEY',first[2])
        self.assertNotEqual(first[0]['GRAFANA_ADMIN_PASSWORD'],'admin123')
        self.assertTrue((self.root/'generated/iam/iam-jwt-private.pem').exists())
        self.assertEqual(read_env(self.root/'deploy/env/core.env'),first[1])
        sre_env = read_env(self.root/'deploy/env/sre-agent.env')
        self.assertEqual(first[1]['MONITORING_SRE_AGENT_TOKEN'], sre_env['MONITORING_SRE_AGENT_TOKEN'])
        self.assertEqual(first[1]['SRE_AGENT_DISPATCH_TOKEN'], sre_env['SRE_AGENT_DISPATCH_TOKEN'])
        self.assertEqual(first[1]['INCIDENT_AUTO_INVESTIGATION_ENABLED'], 'true')
        self.assertGreaterEqual(len(first[1]['INCIDENT_INVESTIGATION_SUBMISSION_KEY']), 32)
        self.assertEqual(sre_env['GEMINI_MODEL'], 'gemini-2.5-flash')
        if os.name!='nt':self.assertEqual((self.root/'deploy/env/core.env').stat().st_mode&0o777,0o600)

    def test_existing_missing_state_fails(self):
        with self.assertRaises(BootstrapError):provision(self.root,True)

    def test_preserve_existing_setting(self):
        path=self.root/'deploy/.env';write_private(self.root,path,render({'CORE_API_HOST_PORT':'19000'}))
        self.assertEqual(provision(self.root)[0]['CORE_API_HOST_PORT'],'19000')

    def test_grpc_cutover_removes_obsolete_transport_and_fleet_restate_settings(self):
        settings, core, fleet = provision(self.root)
        settings['FLEET_MANAGER_BASE_URL'] = 'https://fleet-manager:18081/internal/v1/'
        core['FLEET_MANAGER_BASE_URL'] = settings['FLEET_MANAGER_BASE_URL']
        core['FLEET_MANAGER_GRPC_TARGET'] = 'old-host:18083'
        core['FLEET_ENROLLMENT_EVENT_KEY'] = 'a' * 64
        core['FLEET_OPERATION_SUBMISSION_KEY'] = 'b' * 64
        core['FLEET_UNLINK_API_ENABLED'] = 'true'
        fleet['FLEET_ENROLLMENT_EVENT_KEY'] = 'a' * 64
        fleet['RESTATE_ENROLLMENT_INGRESS_URL'] = 'http://restate:8080'
        fleet['RESTATE_HOST_ENABLED'] = 'true'
        write_private(self.root,self.root/'deploy/.env',render(settings))
        write_private(self.root,self.root/'deploy/env/core.env',render(core))
        write_private(self.root,self.root/'deploy/env/fleet.env',render(fleet))
        new_settings, new_core, new_fleet = provision(self.root,True)
        for values in (new_settings, new_core):
            self.assertNotIn('FLEET_MANAGER_BASE_URL', values)
            self.assertNotIn('FLEET_MANAGER_GRPC_TARGET', values)
        for key in ('FLEET_ENROLLMENT_EVENT_KEY', 'FLEET_OPERATION_SUBMISSION_KEY', 'FLEET_UNLINK_API_ENABLED'):
            self.assertNotIn(key, new_core)
        for key in ('FLEET_ENROLLMENT_EVENT_KEY', 'RESTATE_ENROLLMENT_INGRESS_URL', 'RESTATE_HOST_ENABLED'):
            self.assertNotIn(key, new_fleet)
        self.assertEqual(core['IAM_JWT_PRIVATE_KEY'], new_core['IAM_JWT_PRIVATE_KEY'])
        self.assertEqual(fleet['FLEET_ENROLLMENT_ENCRYPTION_KEY'], new_fleet['FLEET_ENROLLMENT_ENCRYPTION_KEY'])

    def test_invalid_and_duplicate_env(self):
        path=self.root/'deploy/.env';path.write_text('A=one\nA=two\n')
        with self.assertRaises(BootstrapError):read_env(path)
        path.write_text('A=$SECRET\n')
        with self.assertRaises(BootstrapError):read_env(path)

    def test_tracked_path_rejected(self):
        path=self.root/'deploy/.env';path.write_text('A=1\n')
        subprocess.run(['git','-C',str(self.root),'add','-f','deploy/.env'],check=True)
        with self.assertRaises(BootstrapError):provision(self.root)

    def test_validate_key_rejects_malformed_values(self):
        with self.assertRaises(BootstrapError):validate_key('a'*63,'key','hex')
        with self.assertRaises(BootstrapError):validate_key('x','key','base64')

    def test_missing_encryption_key_existing_database(self):
        _,_,fleet=provision(self.root);fleet.pop('FLEET_ENROLLMENT_ENCRYPTION_KEY')
        write_private(self.root,self.root/'deploy/env/fleet.env',render(fleet))
        with self.assertRaises(BootstrapError):provision(self.root,True)

    def test_consumer_projection_preserves_developer_setting(self):
        provision(self.root);repo=Path(self.temp.name)/'core';init(repo)
        (repo/'.gitignore').write_text('.env.local\n')
        marker=repo/'src/platform/config/env.schema.ts';marker.parent.mkdir(parents=True);marker.touch()
        (repo/'.env.local').write_text('LOG_LEVEL=debug\n')
        configure_repo(self.root,repo);first=read_env(repo/'.env.local');configure_repo(self.root,repo)
        self.assertEqual(first,read_env(repo/'.env.local'));self.assertEqual(first['LOG_LEVEL'],'debug')
        self.assertEqual(first['NATS_URL'],'nats://127.0.0.1:4222')
        first['IAM_BROWSER_CSRF_SECRET']='conflict';(repo/'.env.local').write_bytes(render(first))
        with self.assertRaises(BootstrapError):configure_repo(self.root,repo)


class RegistrationTests(unittest.TestCase):
    def test_fresh_registration_no_force(self):
        service={'name':'Service','public':False,'deployment_id':'d','handlers':[{'name':'run'}]}
        responses=[{'services':[service]},None,{'services':[service]},service,{'uri':'http://service:9080'}]
        with patch('deployment.request',side_effect=responses) as request:
            register('http://localhost:9070','http://service:9080',{'Service':False})
            self.assertEqual(request.call_args_list[2].args[1],{'uri':'http://service:9080'})

    def test_repeated_registration_does_not_submit(self):
        service={'name':'Service','public':False,'deployment_id':'d','handlers':[{'name':'run'}]}
        with patch('deployment.request',side_effect=[{'services':[service]},service,service,{'uri':'http://service:9080'}]) as request:
            register('http://localhost:9070','http://service:9080',{'Service':False})
            self.assertEqual(request.call_count,4)

    def test_visibility_mismatch_fails(self):
        with patch('deployment.request',return_value={'services':[{'name':'Service','public':True}]}):
            with self.assertRaises(BootstrapError):register('http://localhost:9070','http://service:9080',{'Service':False})


class SubmoduleTests(unittest.TestCase):
    def test_same_script_two_repositories_and_repeat(self):
        spec=importlib.util.spec_from_file_location('setup_infra',ROOT/'templates/consumer/setup-infra.py')
        module=importlib.util.module_from_spec(spec);spec.loader.exec_module(module)
        with tempfile.TemporaryDirectory() as tmp:
            base=Path(tmp);canonical=base/'ar-imms-infra';init(canonical)
            (canonical/'scripts').mkdir();(canonical/'scripts/bootstrap.py').write_text('# fixture\n')
            subprocess.run(['git','-C',str(canonical),'add','.'],check=True)
            subprocess.run(['git','-C',str(canonical),'-c','user.name=Test','-c','user.email=test@example.test','commit','-qm','infra'],check=True)
            with patch.dict(os.environ,{'GIT_ALLOW_PROTOCOL':'file'}):
                for name in ('core-backend','fleet-manager'):
                    repo=base/name;init(repo)
                    (repo/'README.md').write_text('consumer\n')
                    subprocess.run(['git','-C',str(repo),'add','.'],check=True)
                    subprocess.run(['git','-C',str(repo),'-c','user.name=Test','-c','user.email=test@example.test','commit','-qm','consumer'],check=True)
                    path=module.setup(repo,str(canonical));self.assertEqual(path,repo/'shared/infra')
                    self.assertEqual(module.setup(repo,str(canonical)),path)
                    self.assertEqual(module.git(path,'rev-parse','HEAD'),module.git(canonical,'rev-parse','HEAD'))

    def test_existing_unrelated_path_is_never_replaced(self):
        spec=importlib.util.spec_from_file_location('setup_infra',ROOT/'templates/consumer/setup-infra.py')
        module=importlib.util.module_from_spec(spec);spec.loader.exec_module(module)
        with tempfile.TemporaryDirectory() as tmp:
            base=Path(tmp);canonical=base/'ar-imms-infra';init(canonical)
            (canonical/'scripts').mkdir();(canonical/'scripts/bootstrap.py').write_text('# fixture\n')
            subprocess.run(['git','-C',str(canonical),'add','.'],check=True)
            subprocess.run(['git','-C',str(canonical),'-c','user.name=Test','-c','user.email=test@example.test','commit','-qm','infra'],check=True)
            repo=base/'consumer';init(repo);occupied=repo/'shared/infra';occupied.mkdir(parents=True);(occupied/'keep').write_text('keep')
            with self.assertRaises(RuntimeError):module.setup(repo,str(canonical))
            self.assertEqual((occupied/'keep').read_text(),'keep')

if __name__=='__main__':unittest.main()
