"""Read-only runtime PKI validation when the offline CA password is unavailable."""
import json
import os
import re
from pathlib import Path

from environment import BootstrapError, run


def validate_runtime_pki(root: Path, target: Path):
    """Validate the three trust domains without opening or modifying CA keys."""
    config = json.loads((root / 'pki/config.example.json').read_text(encoding='utf-8'))
    warning = int(config['renewalWarningHours']) * 3600
    seen = set()

    def openssl(*args):
        return run(['openssl', *args], capture=True)

    def require_file(path):
        if not path.is_file() or path.is_symlink():
            raise BootstrapError(f'Missing or unsafe PKI file: {path.relative_to(target)}')

    def require(condition, label):
        if not condition:
            raise BootstrapError(f'PKI runtime validation failed: {label}')

    def extension(cert, name):
        output = openssl('x509', '-in', cert, '-noout', '-ext', name).decode()
        return re.sub(r'\s+', '', '\n'.join(output.splitlines()[1:]))

    def check_cert(cert, cn):
        require_file(cert)
        openssl('x509', '-in', cert, '-checkend', str(warning), '-noout')
        subject = openssl('x509', '-in', cert, '-noout', '-subject', '-nameopt', 'RFC2253')
        require(subject.decode().strip() == f'subject=CN={cn}', f'{cn}: subject')
        public = openssl('x509', '-in', cert, '-noout', '-pubkey').strip()
        require(public not in seen, f'{cn}: reused key')
        seen.add(public)
        return public

    require(target.is_dir() and not target.is_symlink(), 'missing or unsafe PKI directory')
    require(not any(p.is_symlink() for p in target.rglob('*')), 'symlink in PKI directory')
    roots = {}
    for name in ('client', 'fleet', 'ingress'):
        cert = target / 'ca' / name / 'root.crt'
        check_cert(cert, f'AR-IMMS {name} Root CA')
        require(extension(cert, 'basicConstraints') == 'CA:TRUE,pathlen:0', f'{name}: root constraints')
        require(extension(cert, 'keyUsage') == 'CertificateSign,CRLSign', f'{name}: root key usage')
        openssl('verify', '-trusted', cert, '-check_ss_sig', cert)
        roots[name] = cert

    identities = [('coreClient', 'core/client', 'client', 'client'),
                  ('fleetServer', 'fleet/server', 'fleet', 'server'),
                  ('ingressClient', 'ingress/client', 'client', 'client'),
                  ('ingressServer', 'ingress/server', 'ingress', 'server')]
    for name, path, issuer, role in identities:
        identity = config['identities'][name]
        cert, key = target / (path + '.crt'), target / (path + '.key')
        public = check_cert(cert, identity['commonName'])
        require_file(key)
        if os.name != 'nt':
            require(key.stat().st_mode & 0o777 in (0o400, 0o600) and key.stat().st_uid == os.getuid(), f'{path}: key permissions')
        require(public == openssl('pkey', '-in', key, '-passin', 'pass:', '-pubout').strip(), f'{path}: key mismatch')
        require(extension(cert, 'basicConstraints') == 'CA:FALSE', f'{path}: leaf constraints')
        require(extension(cert, 'keyUsage') == 'DigitalSignature', f'{path}: key usage')
        require(extension(cert, 'extendedKeyUsage') == ('TLSWebServerAuthentication' if role == 'server' else 'TLSWebClientAuthentication'), f'{path}: EKU')
        openssl('verify', '-trusted', roots[issuer], '-purpose', 'ssl' + role, cert)
        # Existing PKI baseline supports DNS and IPv4 SANs only.
        expected = {('IPAddress:' if re.fullmatch(r'\d+(\.\d+){3}', san) else 'DNS:') + san for san in identity['sans']}
        actual = set(filter(None, extension(cert, 'subjectAltName').split(',')))
        require({v.lower() for v in actual} == {v.lower() for v in expected}, f'{path}: SAN mismatch')
        print(f'PASS: runtime PKI {path}')
    print('PKI reuse: CA private keys and Windows ACLs not validated; no issuance or renewal.')
