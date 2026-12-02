"""Bounded local HTTP/process helpers; do not print response bodies or secrets."""
import ctypes
import json
import os
from contextlib import contextmanager
import re
import subprocess
import ssl
import time
import urllib.error
import urllib.request
from pathlib import Path


class Failure(RuntimeError):
    pass


class NotReady(Failure):
    pass


@contextmanager
def host_lock():
    """Serialize native mutation runs across Windows sessions."""
    if os.name != 'nt' or not ctypes.windll.shell32.IsUserAnAdmin():
        raise Failure('Run from elevated Windows PowerShell')
    kernel = ctypes.WinDLL('kernel32', use_last_error=True)
    kernel.CreateMutexW.argtypes = (ctypes.c_void_p, ctypes.c_int, ctypes.c_wchar_p)
    kernel.CreateMutexW.restype = ctypes.c_void_p
    kernel.CloseHandle.argtypes = (ctypes.c_void_p,)
    kernel.ReleaseMutex.argtypes = (ctypes.c_void_p,)
    ctypes.set_last_error(0)
    handle = kernel.CreateMutexW(None, 1, 'Global\\AR-IMMS-D03-NativeAcceptance')
    if not handle:
        raise Failure('Cannot acquire native acceptance lock')
    if ctypes.get_last_error() == 183:  # ERROR_ALREADY_EXISTS
        kernel.CloseHandle(handle)
        raise Failure('Another D03 runner holds the host lock')
    try:
        yield
    finally:
        kernel.ReleaseMutex(handle)
        kernel.CloseHandle(handle)


def require(condition, message):
    if not condition:
        raise Failure(message)


def command(args, *, cwd=None, secret=None, timeout=30, label=None, combined=False):
    label = label or str(args[0])
    try:
        result = subprocess.run([str(a) for a in args], cwd=cwd,
                                input=None if secret is None else secret.encode('utf-8'),
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT if combined else subprocess.PIPE,
                                timeout=timeout, check=False)
    except (OSError, subprocess.TimeoutExpired):
        raise Failure(f'{label}: process unavailable or timed out; inspect local state') from None
    require(result.returncode == 0, f'{label}: exit {result.returncode}; inspect local state')
    return result.stdout.decode('utf-8', errors='replace').strip()


# Loopback only; neither system proxy nor redirects may receive bearer tokens.
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())


def request(url, *, method='GET', body=None, token=None, headers=None, expected=200):
    req_headers = {'Accept': 'application/json'}
    if body is not None:
        req_headers['Content-Type'] = 'application/json'
    if token:
        req_headers['Authorization'] = 'Bearer ' + token
    req_headers.update(headers or {})
    req = urllib.request.Request(url, method=method, headers=req_headers,
                                 data=None if body is None else json.dumps(body).encode())
    try:
        with OPENER.open(req, timeout=8) as response:
            require(response.status == expected, f'{method} {url}: unexpected HTTP status')
            raw = response.read(4_000_001)
            require(len(raw) <= 4_000_000, 'HTTP response exceeds bound')
            return raw
    except urllib.error.HTTPError as exc:
        if method == 'GET' and exc.code in (404, 502, 503, 504):
            raise NotReady(f'{method} {url}: HTTP {exc.code}') from None
        raise Failure(f'{method} {url}: HTTP {exc.code}; no automatic mutation replay') from None
    except (OSError, urllib.error.URLError):
        error = NotReady if method == 'GET' else Failure
        raise error(f'{method} {url}: connection failure; inspect state') from None


def json_request(url, **kwargs):
    try:
        return json.loads(request(url, **kwargs))
    except ValueError:
        raise Failure('Invalid JSON response') from None


def wait(label, probe, seconds=180, interval=2):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        try:
            value = probe()
            if value is not None and value is not False:
                return value
        except NotReady:
            pass
        time.sleep(min(interval, max(0, deadline - time.monotonic())))
    raise Failure(f'Timeout: {label}; preserve fixtures and operation IDs')


class Core:
    def __init__(self, identifier, password):
        self.base = 'http://127.0.0.1:18080/api/v1'
        self.token = self.refresh = None
        self.auth('login', {'identifier': identifier, 'password': password})

    def auth(self, route, body):
        data = json_request(self.base + '/auth/' + route, method='POST', body=body)['data']
        require(not data.get('must_change_password'), 'Change initial admin password before D03')
        self.token, self.refresh = data['access_token'], data['refresh_token']
        self.expiry = time.monotonic() + int(data['expires_in'])

    def call(self, path, *, method='GET', body=None, headers=None, expected=200):
        if time.monotonic() >= self.expiry - 30:
            self.auth('refresh', {'refresh_token': self.refresh})
        return json_request(self.base + path, method=method, body=body,
                            token=self.token, headers=headers, expected=expected)['data']

    def close(self):
        self.token = self.refresh = None


def status():
    return json_request('http://127.0.0.1:13134/v1/status')


def counters():
    raw = request('http://127.0.0.1:18889/metrics').decode('utf-8')
    result = {'sent': 0, 'send_failed': 0}
    for line in raw.splitlines():
        m = re.match(r'^otelcol_exporter_(sent|send_failed)_metric_points\{([^}]*)\}\s+(\S+)', line)
        if m and 'exporter="otlphttp/gateway"' in m[2]:
            result[m[1]] += int(float(m[3]))
    return result


def log_contains(container, since, *fragments):
    output = command(['docker', 'logs', '--since', since, container], label='Docker logs', combined=True)
    # docker logs may also write to stderr; normal Fleet slog output is stderr.
    return any(all(f in line for f in fragments) for line in output.splitlines())


def otlp_auth_probe(ca, token, expected):
    """Empty resource list is intentionally invalid *after* auth; do not ingest fake metrics."""
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                        urllib.request.HTTPSHandler(context=ssl.create_default_context(cafile=str(ca))))
    req = urllib.request.Request('https://127.0.0.1:14319/v1/metrics', method='POST',
                                 data=b'{"resourceMetrics":[]}', headers={
                                     'Content-Type': 'application/json', 'Authorization': 'Bearer ' + token})
    try:
        with opener.open(req, timeout=8) as response:
            code = response.status
    except urllib.error.HTTPError as exc:
        code = exc.code
        exc.close()
    except (OSError, urllib.error.URLError):
        raise Failure('OTLP TLS/auth probe unavailable') from None
    require(code == expected, f'OTLP authorization probe: expected HTTP {expected}, got {code}')
    return code


def read_otlp_token(data_dir):
    # The native Agent already materializes this file with SYSTEM/Admin-only ACLs.
    # Read it only for this acceptance run; never copy it or modify its ACL.
    path = Path(data_dir) / 'credentials/otlp-collector.token'
    require(path.is_file() and not path.is_symlink(), 'Protected OTLP token file missing')
    with path.open('rb') as stream:
        raw = stream.read(257)
    require(32 <= len(raw) <= 256 and re.fullmatch(rb'[A-Za-z0-9_\-]+', raw), 'Unexpected OTLP token format')
    return raw.decode('ascii')


def save_evidence(path, evidence):
    path = Path(path)
    temp = path.with_suffix('.tmp')
    temp.write_text(json.dumps(evidence, indent=2) + '\n', encoding='utf-8')
    temp.replace(path)
