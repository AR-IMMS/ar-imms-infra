"""Real OpenSSL fixtures for passwordless runtime validation."""
import importlib.util
import os
import shutil
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'scripts/lib'))
from environment import BootstrapError, run
from pki_reuse import validate_runtime_pki

spec = importlib.util.spec_from_file_location('bootstrap_entry', ROOT / 'scripts/bootstrap.py')
bootstrap = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bootstrap)


class ReuseTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.fixture = Path(cls.tmp.name) / 'fixture'
        cls.fixture.mkdir()
        for name in ('client', 'fleet', 'ingress'):
            base = cls.fixture / 'ca' / name / 'root'
            base.parent.mkdir(parents=True)
            run(['openssl', 'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256',
                 '-keyout', str(base)+'.key', '-out', str(base)+'.crt', '-days', '365',
                 '-passout', 'pass:fixture-only', '-subj', f'/CN=AR-IMMS {name} Root CA',
                 '-addext', 'basicConstraints=critical,CA:TRUE,pathlen:0',
                 '-addext', 'keyUsage=critical,keyCertSign,cRLSign'], capture=True)
        for path, cn, issuer, role, sans in (
            ('core/client', 'core-backend-local', 'client', 'clientAuth', ''),
            ('fleet/server', 'fleet-manager', 'fleet', 'serverAuth', 'DNS:fleet-manager,DNS:localhost,IP:127.0.0.1'),
            ('ingress/client', 'ar-imms-otlp-ingress-uat', 'client', 'clientAuth', ''),
            ('ingress/server', 'otlp-ingress', 'ingress', 'serverAuth', 'DNS:otlp-ingress,DNS:localhost,IP:127.0.0.1')):
            base = cls.fixture / path
            base.parent.mkdir(exist_ok=True)
            csr = base.with_suffix('.csr')
            ext = base.with_suffix('.ext')
            key = base.with_suffix('.key')
            run(['openssl', 'req', '-new', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-noenc', '-keyout', key, '-out', csr, '-subj', f'/CN={cn}'], capture=True)
            key.chmod(0o600)
            ext.write_text('basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage='+role+'\n'+('subjectAltName='+sans+'\n' if sans else ''))
            ca = cls.fixture / 'ca' / issuer / 'root'
            run(['openssl', 'x509', '-req', '-in', csr, '-CA', ca.with_suffix('.crt'), '-CAkey', ca.with_suffix('.key'), '-passin', 'pass:fixture-only', '-CAcreateserial', '-days', '90', '-extfile', ext, '-out', base.with_suffix('.crt')], capture=True)
            csr.unlink(); ext.unlink()

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.target = self.root / 'generated/pki-three'
        shutil.copytree(self.fixture, self.target)
        (self.root / 'pki').mkdir()
        shutil.copy(ROOT / 'pki/config.example.json', self.root / 'pki')
        self.settings = {'PKI_DIR': '../generated/pki-three'}

    def tearDown(self):
        self.temp.cleanup()

    def test_reuse_read_only_without_ca_password(self):
        before = {p.relative_to(self.target): p.read_bytes() for p in self.target.rglob('*') if p.is_file()}
        bootstrap.pki(self.root, self.settings, None, True)
        after = {p.relative_to(self.target): p.read_bytes() for p in self.target.rglob('*') if p.is_file()}
        self.assertEqual(before, after)
        self.assertFalse((self.root / 'generated/pki-root.pass').exists())

    def test_missing_certificate(self):
        (self.target / 'fleet/server.crt').unlink()
        with self.assertRaises(BootstrapError):
            validate_runtime_pki(self.root, self.target)

    def test_wrong_leaf_key(self):
        shutil.copyfile(self.target / 'ingress/server.key', self.target / 'fleet/server.key')
        with self.assertRaises(BootstrapError):
            validate_runtime_pki(self.root, self.target)

    def test_wrong_root(self):
        shutil.copyfile(self.target / 'ca/ingress/root.crt', self.target / 'ca/fleet/root.crt')
        with self.assertRaises(BootstrapError):
            validate_runtime_pki(self.root, self.target)

    def test_explicit_missing_password_fails(self):
        with self.assertRaises(BootstrapError):
            bootstrap.pki(self.root, self.settings, str(self.root / 'missing.pass'), True)

    def test_existing_deployment_missing_pki_fails(self):
        shutil.rmtree(self.target)
        with self.assertRaises(BootstrapError):
            bootstrap.pki(self.root, self.settings, None, True)

    def test_password_available_uses_original_provisioner(self):
        password = self.root / 'generated/pki-root.pass'
        password.write_text('fixture-only')
        with patch.object(bootstrap, 'run') as provisioner:
            bootstrap.pki(self.root, self.settings, None, True)
        provisioner.assert_called_once()
        self.assertIn(password, provisioner.call_args.args[0])
