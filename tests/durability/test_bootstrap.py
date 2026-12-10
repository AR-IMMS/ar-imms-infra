"""Durability provisioning and isolated lifecycle regression tests."""
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'scripts/lib'))
import durability
from environment import BootstrapError, read_env, render, write_private


class DurabilityProvisionTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name) / 'infra'
        self.root.mkdir()
        subprocess.run(['git', 'init', '-q', str(self.root)], check=True)
        shutil.copy(ROOT / '.gitignore', self.root / '.gitignore')
        shutil.copytree(ROOT / 'deploy', self.root / 'deploy',
                        ignore=shutil.ignore_patterns('.env', '*.env'))

    def tearDown(self):
        self.temp.cleanup()

    def _identity(self):
        path = self.root / 'deploy/env/durability.env'
        settings = read_env(path)
        settings['DURABILITY_RESTATE_IDENTITY_KEYS'] = 'publickeyv1_abc123'
        write_private(self.root, path, render(settings))

    def test_repeat_keeps_secrets_and_normal_files_untouched(self):
        normal = self.root / 'deploy/.env'
        normal.write_text('IAM_BROWSER_CSRF_SECRET=normal-secret\n', encoding='utf-8')
        first = durability._provision(self.root, False)
        self._identity()
        paths = [self.root / name for name in (durability.SIGNING, durability.IAM_PRIVATE,
                 'deploy/env/core.durability.env', 'deploy/env/fleet.durability.env')]
        before = [path.read_bytes() for path in paths]
        second = durability._provision(self.root, True)
        self.assertEqual(before, [path.read_bytes() for path in paths])
        self.assertEqual(first['FLEET_ENROLLMENT_EVENT_KEY'], second['FLEET_ENROLLMENT_EVENT_KEY'])
        self.assertNotEqual(second['FLEET_ENROLLMENT_EVENT_KEY'], second['FLEET_OPERATION_SUBMISSION_KEY'])
        self.assertEqual(normal.read_text(encoding='utf-8'), 'IAM_BROWSER_CSRF_SECRET=normal-secret\n')

    def test_missing_persistent_credentials_fail_without_regeneration(self):
        durability._provision(self.root, False)
        self._identity()
        cases = [('deploy/env/durability.env', 'FLEET_ENROLLMENT_EVENT_KEY'),
                 ('deploy/env/durability.env', 'FLEET_OPERATION_SUBMISSION_KEY'),
                 ('deploy/env/durability.env', 'DURABILITY_RESTATE_IDENTITY_KEYS'),
                 ('deploy/env/core.durability.env', 'AGENT_ENROLLMENT_RECOVERY_KEY'),
                 ('deploy/env/fleet.durability.env', 'FLEET_ENROLLMENT_ENCRYPTION_KEY')]
        for filename, key in cases:
            with self.subTest(key=key):
                path = self.root / filename
                original = path.read_bytes()
                values = read_env(path)
                values.pop(key)
                write_private(self.root, path, render(values))
                with self.assertRaises(BootstrapError):
                    durability._provision(self.root, True)
                self.assertNotIn(key, read_env(path))
                path.write_bytes(original)
        signing = self.root / durability.SIGNING
        signing.unlink()
        with self.assertRaises(BootstrapError):
            durability._provision(self.root, True)
        self.assertFalse(signing.exists())

    def test_existing_volumes_require_all_environment_files(self):
        with self.assertRaises(BootstrapError):
            durability._provision(self.root, True)
        self.assertFalse((self.root / durability.SIGNING).exists())

    def test_mismatched_iam_pair_is_not_replaced(self):
        durability._provision(self.root, False)
        path = self.root / 'deploy/env/core.durability.env'
        values = read_env(path)
        values['IAM_JWT_PUBLIC_KEY'] = ''
        write_private(self.root, path, render(values))
        before = (self.root / durability.IAM_PRIVATE).read_bytes()
        with self.assertRaises(BootstrapError):
            durability._provision(self.root, False)
        self.assertEqual(before, (self.root / durability.IAM_PRIVATE).read_bytes())

    def test_compose_isolated_and_strips_shell_interpolation(self):
        durability._provision(self.root, False)
        with patch.dict(os.environ, {'COMPOSE_PROJECT_NAME': 'ar-imms',
                                     'PKI_DIR': '/unsafe', 'OTLP_INGRESS_FLEET_ORIGIN': 'http://unsafe'}), \
             patch.object(durability, 'run', return_value=b'') as run:
            durability.compose(self.root, 'config', '--quiet')
        args = run.call_args.args[0]
        self.assertIn('ar-imms-durability', args)
        self.assertIn('compose.durability.yaml', args)
        self.assertIn('compose.fleet-events.durability.yaml', args)
        self.assertNotIn('compose.bootstrap.yaml', args)
        env = run.call_args.kwargs['env']
        self.assertNotIn('COMPOSE_PROJECT_NAME', env)
        self.assertNotIn('PKI_DIR', env)
        self.assertNotIn('OTLP_INGRESS_FLEET_ORIGIN', env)


class DurabilityLifecycleTests(unittest.TestCase):
    def test_start_bootstraps_before_event_overlay_and_registers_safely(self):
        root = Path('/infra')
        with patch.object(durability, 'compose', return_value=b'') as compose, \
             patch.object(durability, '_identity') as identity, \
             patch.object(durability, 'build_ingress') as build_ingress, \
             patch.object(durability, 'register') as register, \
             patch.object(durability, 'wait'), \
             patch.object(durability.ssl, 'create_default_context'):
            durability._start(root, {})
        self.assertFalse(compose.call_args_list[0].kwargs['events'])
        self.assertFalse(compose.call_args_list[1].kwargs['events'])
        identity.assert_called_once_with(root, {})
        build_ingress.assert_called_once_with(root, {}, 'ar-imms-local/otlp-ingress:durability')
        uris = [call.args[1] for call in register.call_args_list]
        self.assertEqual(uris, ['http://fleet-manager:9081', 'http://core-backend:9080',
                                'http://fleet-durability-caller:19080'])
        self.assertTrue(all(call.args[0] == 'http://127.0.0.1:39070' for call in register.call_args_list))
        commands = [call.args for call in compose.call_args_list]
        self.assertTrue(any(any('dist/app/commands/migrate-mongodb.js' in str(arg) for arg in call) for call in commands))
        self.assertTrue(any(any('dist/modules/iam/scripts/seed-initial-admin.js' in str(arg) for arg in call) for call in commands))

    def test_down_never_removes_volumes(self):
        with patch.object(durability, 'compose') as compose:
            durability.down(Path('/infra'))
        compose.assert_called_once_with(Path('/infra'), 'stop', events=False)

    def test_changed_restate_identity_fails_closed(self):
        with patch.object(durability, 'compose', return_value=b'publickeyv1_new'), \
             patch.object(durability, 'write_private') as write:
            with self.assertRaises(BootstrapError):
                durability._identity(Path('/infra'), {'DURABILITY_RESTATE_IDENTITY_KEYS': 'publickeyv1_old'})
        write.assert_not_called()


if __name__ == '__main__':
    unittest.main()
