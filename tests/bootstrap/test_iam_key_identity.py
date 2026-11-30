"""Regression tests for PEM formatting and actual JWT key conflicts."""
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / 'scripts/lib'))
from environment import BootstrapError, generate_pem, iam_keys, public_pem


class IAMKeyIdentityTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        subprocess.run(['git', 'init', '-q', str(self.root)], check=True)
        (self.root / '.gitignore').write_text('/generated/\n')
        self.private = generate_pem('RSA')
        self.public = public_pem(self.private)
        self.core = {'IAM_JWT_PRIVATE_KEY': self.private.decode(),
                     'IAM_JWT_PUBLIC_KEY': self.public.decode()}

    def test_accepts_crlf_public_key(self):
        self.core['IAM_JWT_PUBLIC_KEY'] = self.public.decode().replace('\r\n', '\n').replace('\n', '\r\n')
        iam_keys(self.root, self.core, True)
        self.assertEqual(public_pem(self.private).strip(), self.core['IAM_JWT_PUBLIC_KEY'].encode().strip())

    def test_accepts_existing_public_file_with_crlf(self):
        iam_keys(self.root, self.core, True)
        path = self.root / 'generated/iam/iam-jwt-public.pem'
        path.write_bytes(self.public.replace(b'\r\n', b'\n').replace(b'\n', b'\r\n'))
        iam_keys(self.root, self.core, True)

    def test_rejects_different_public_key(self):
        self.core['IAM_JWT_PUBLIC_KEY'] = public_pem(generate_pem('RSA')).decode()
        with self.assertRaisesRegex(BootstrapError, 'does not match'):
            iam_keys(self.root, self.core, True)
        self.assertFalse((self.root / 'generated/iam/iam-jwt-private.pem').exists())

    def test_rejects_different_stored_private_key(self):
        iam_keys(self.root, self.core, True)
        path = self.root / 'generated/iam/iam-jwt-private.pem'
        different = generate_pem('RSA')
        path.write_bytes(different)
        with self.assertRaisesRegex(BootstrapError, 'disagree'):
            iam_keys(self.root, self.core, True)
        self.assertEqual(path.read_bytes(), different)
