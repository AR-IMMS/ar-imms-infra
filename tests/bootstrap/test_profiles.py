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
                settings = {key: '.' for key in ('CORE_BUILD_CONTEXT', 'FLEET_BUILD_CONTEXT', 'TELEMETRY_BUILD_CONTEXT')}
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
