"""CLI profile routing and non-destructive normal shutdown."""
import importlib.util
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location('bootstrap_profiles', ROOT / 'scripts/bootstrap.py')
bootstrap = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bootstrap)


class ProfileTests(unittest.TestCase):
    def test_normal_setup_and_up_use_secure_bootstrap(self):
        for arguments in ([], ['setup'], ['up']):
            with self.subTest(arguments=arguments), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                settings = {key: '.' for key in ('CORE_BUILD_CONTEXT', 'FLEET_BUILD_CONTEXT')}
                settings['INGRESS_BUILD_CONTEXT'] = 'https://example.com/agent.git#' + 'a' * 40
                settings['CORE_API_HOST_PORT'] = '8000'
                (root / 'deploy').mkdir()
                with patch.object(sys, 'argv', ['bootstrap.py', *arguments]), \
                     patch.object(bootstrap, 'canonical', return_value=root), \
                     patch.object(bootstrap.shutil, 'which', return_value='tool'), \
                     patch.object(bootstrap, 'ignored'), \
                     patch.object(bootstrap, 'run', return_value='existing-volume'), \
                     patch.object(bootstrap, 'provision', return_value=(settings, {}, {})) as provision, \
                     patch.object(bootstrap, 'pki') as pki, \
                     patch.object(bootstrap, 'signing') as signing, \
                     patch.object(bootstrap, 'start') as start:
                    bootstrap.main()
                provision.assert_called_once_with(root, True)
                pki.assert_called_once_with(root, settings, None, True)
                signing.assert_called_once_with(root, settings, True)
                start.assert_called_once_with(root, settings, {}, {})

    def test_ingress_context_accepts_local_checkout_and_rejects_unpinned_remote(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'deploy').mkdir()
            dockerfile = root / 'ingress/infra/observability/otlp-ingress/Dockerfile'
            dockerfile.parent.mkdir(parents=True)
            dockerfile.touch()
            settings = {'CORE_BUILD_CONTEXT': '.', 'FLEET_BUILD_CONTEXT': '.',
                        'INGRESS_BUILD_CONTEXT': '../ingress'}
            bootstrap.validate_build_contexts(root, settings)
            for context in ('https://example.com/agent.git#main',
                            'https://example.com/agent.git',
                            '../missing'):
                with self.subTest(context=context), self.assertRaises(bootstrap.BootstrapError):
                    bootstrap.validate_build_contexts(root, {**settings, 'INGRESS_BUILD_CONTEXT': context})

    def test_remote_ingress_build_uses_docker_git_context(self):
        import deployment
        root = Path('/infra')
        context = 'https://example.com/agent.git#' + 'a' * 40
        with patch.object(deployment, 'run') as run:
            deployment.build_ingress(root, {'INGRESS_BUILD_CONTEXT': context}, 'ingress:test')
        run.assert_called_once_with(
            ['docker', 'build', '-t', 'ingress:test', '-f',
             'infra/observability/otlp-ingress/Dockerfile', context],
            cwd=root / 'deploy')

    def test_normal_project_isolation_rejects_durability(self):
        import deployment
        with patch.dict(deployment.os.environ, {'COMPOSE_PROJECT_NAME': 'ar-imms-fresh-verify'}):
            self.assertEqual(deployment.normal_project(), 'ar-imms-fresh-verify')
        for name in ('ar-imms-durability', '../invalid', ''):
            with self.subTest(name=name), patch.dict(deployment.os.environ, {'COMPOSE_PROJECT_NAME': name}):
                with self.assertRaises(bootstrap.BootstrapError):
                    deployment.normal_project()

    def test_normal_down_preserves_volumes(self):
        root = Path('/infra')
        with patch.object(sys, 'argv', ['bootstrap.py', 'down']), \
             patch.object(bootstrap, 'canonical', return_value=root), \
             patch.object(bootstrap, 'compose') as compose:
            bootstrap.main()
        compose.assert_called_once_with(root, 'stop')

    def test_durability_actions_route_to_profile(self):
        root = Path('/infra')
        profile = types.SimpleNamespace(**{name: Mock() for name in ('setup', 'up', 'down')})
        for action in ('setup', 'up', 'down'):
            with self.subTest(action=action), \
                 patch.object(sys, 'argv', ['bootstrap.py', action, '--profile', 'durability']), \
                 patch.object(bootstrap, 'canonical', return_value=root), \
                 patch.dict(sys.modules, {'durability': profile}):
                bootstrap.main()
            getattr(profile, action).assert_called_once_with(root)

    def test_ticket_actions_route_to_profile(self):
        root = Path('/infra')
        profile = types.SimpleNamespace(**{name: Mock() for name in ('setup', 'up', 'down')})
        for action in ('setup', 'up'):
            with self.subTest(action=action), \
                 patch.object(sys, 'argv', ['bootstrap.py', action, '--profile', 'ticket']), \
                 patch.object(bootstrap, 'canonical', return_value=root), \
                 patch.dict(sys.modules, {'ticket': profile}):
                bootstrap.main()
            mock_fn = getattr(profile, action)
            mock_fn.assert_called_once()
            self.assertEqual(mock_fn.call_args.args[0], root)
            self.assertIs(mock_fn.call_args.args[1].pki, bootstrap.pki)
            self.assertIs(mock_fn.call_args.args[1].signing, bootstrap.signing)
            self.assertIs(mock_fn.call_args.args[1].validate_build_contexts, bootstrap.validate_build_contexts)
            self.assertEqual(mock_fn.call_args.kwargs, {'pki_password_file': None})
            mock_fn.reset_mock()
        with patch.object(sys, 'argv', ['bootstrap.py', 'down', '--profile', 'ticket']), \
             patch.object(bootstrap, 'canonical', return_value=root), \
             patch.dict(sys.modules, {'ticket': profile}):
            bootstrap.main()
        profile.down.assert_called_once_with(root)

    def test_ticket_env_provisioning_generates_and_preserves_secrets(self):
        import ticket
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'deploy/env').mkdir(parents=True)
            (root / 'deploy/env/ticket.env.example').write_text(
                'ZAMMAD_POSTGRES_USER=zammad\nZAMMAD_POSTGRES_PASSWORD=\nTICKET_EVIDENCE_SIGNING_KEY=\n',
                encoding='utf-8',
            )
            with patch.object(ticket, 'ignored'), patch.object(ticket, 'write_private') as write_priv:
                first = ticket._provision_ticket_env(root, existing=False)
                self.assertTrue(first['ZAMMAD_POSTGRES_PASSWORD'])
                self.assertGreaterEqual(len(first['TICKET_EVIDENCE_SIGNING_KEY']), 32)
                write_priv.assert_called_once()

                (root / 'deploy/env/ticket.env').write_text(
                    f"ZAMMAD_POSTGRES_USER=zammad\n"
                    f"ZAMMAD_POSTGRES_PASSWORD={first['ZAMMAD_POSTGRES_PASSWORD']}\n"
                    f"TICKET_EVIDENCE_SIGNING_KEY={first['TICKET_EVIDENCE_SIGNING_KEY']}\n",
                    encoding='utf-8',
                )
                second = ticket._provision_ticket_env(root, existing=True)
                self.assertEqual(second['ZAMMAD_POSTGRES_PASSWORD'], first['ZAMMAD_POSTGRES_PASSWORD'])
                self.assertEqual(second['TICKET_EVIDENCE_SIGNING_KEY'], first['TICKET_EVIDENCE_SIGNING_KEY'])

    def test_ticket_env_provisioning_requires_file_when_ticket_volumes_exist(self):
        import ticket
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'deploy/env').mkdir(parents=True)
            (root / 'deploy/env/ticket.env.example').write_text(
                'ZAMMAD_POSTGRES_USER=zammad\nZAMMAD_POSTGRES_PASSWORD=\nTICKET_EVIDENCE_SIGNING_KEY=\n',
                encoding='utf-8',
            )
            with patch.object(ticket, 'ignored'), patch.object(ticket, 'write_private'):
                with self.assertRaises(bootstrap.BootstrapError):
                    ticket._provision_ticket_env(root, existing=True)

    def test_ticket_stack_treats_normal_only_volumes_as_fresh_ticket_env(self):
        import ticket
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'generated').mkdir()
            settings = {'RESTATE_ADMIN_HOST_PORT': '9070', 'CORE_API_HOST_PORT': '18080'}
            bootstrap_mod = types.SimpleNamespace(
                validate_build_contexts=Mock(),
                pki=Mock(),
                signing=Mock(),
            )
            with patch.object(ticket.shutil, 'which', return_value='tool'), \
                 patch.object(ticket, 'ignored'), \
                 patch.object(ticket, 'normal_project', return_value='ar-imms'), \
                 patch.object(ticket, 'run', return_value=b'ar-imms_mongodb-data\nar-imms_restate-data\n'), \
                 patch.object(ticket, 'provision', return_value=(settings, {}, {})) as mock_prov, \
                 patch.object(ticket, '_provision_ticket_env', return_value={}) as mock_ticket_env, \
                 patch.object(ticket, 'compose', side_effect=RuntimeError('stop-after-provision')):
                with self.assertRaisesRegex(RuntimeError, 'stop-after-provision'):
                    ticket.up(root, bootstrap_mod)
            mock_prov.assert_called_once_with(root, True)
            mock_ticket_env.assert_called_once_with(root, False)

    def test_legacy_configure_repo_option(self):
        root = Path('/infra')
        with patch.object(sys, 'argv', ['bootstrap.py', '--configure-repo', 'consumer']), \
             patch.object(bootstrap, 'canonical', return_value=root), \
             patch.object(bootstrap, 'configure_repo') as configure:
            bootstrap.main()
        configure.assert_called_once_with(root, Path('consumer'))

    def test_incompatible_options_are_rejected(self):
        for arguments in (['down', '--verify-only'], ['--profile', 'durability', '--frontend-smoke']):
            with self.subTest(arguments=arguments), \
                 patch.object(sys, 'argv', ['bootstrap.py', *arguments]), \
                 patch('sys.stderr'):
                with self.assertRaises(SystemExit):
                    bootstrap.main()


if __name__ == '__main__':
    unittest.main()
