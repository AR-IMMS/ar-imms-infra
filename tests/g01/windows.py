"""Suspend only the native test service's own pinned Supervisor; always resume."""
import ctypes
import json
from contextlib import contextmanager
from pathlib import Path
import time

from support import Failure, require, wait
from run_d03 import ps, SERVICE
from checks import detail, timestamp, active


def supervisor_pid():
    raw = ps(f'''$ErrorActionPreference = 'Stop'
$s = Get-CimInstance Win32_Service -Filter "Name='{SERVICE}'"
if (!$s -or $s.State -ne 'Running' -or !$s.ProcessId) {{ throw 'Agent service not running' }}
$all = @(Get-CimInstance Win32_Process)
$owned = @([int]$s.ProcessId)
for ($i=0; $i -lt 8; $i++) {{
    $next = @($all | Where-Object {{ [int]$_.ParentProcessId -in $owned }} | ForEach-Object {{ [int]$_.ProcessId }})
    $owned = @($owned + $next | Sort-Object -Unique)
}}
@($all | Where-Object {{ $_.Name -eq 'opampsupervisor_0.160.0_windows_amd64.exe' -and [int]$_.ProcessId -in $owned }} | Select-Object ProcessId,ExecutablePath,CreationDate) | ConvertTo-Json -AsArray -Compress''')
    rows = json.loads(raw)
    require(len(rows) == 1 and rows[0]['ExecutablePath'], 'Cannot uniquely identify the service-owned Supervisor')
    return rows[0]


@contextmanager
def suspended(process):
    # Undocumented Windows NT APIs: test-only fault injection, no production use.
    kernel = ctypes.WinDLL('kernel32', use_last_error=True)
    nt = ctypes.WinDLL('ntdll')
    kernel.OpenProcess.argtypes = (ctypes.c_uint32, ctypes.c_int, ctypes.c_uint32)
    kernel.OpenProcess.restype = ctypes.c_void_p
    kernel.CloseHandle.argtypes = (ctypes.c_void_p,)
    kernel.QueryFullProcessImageNameW.argtypes = (ctypes.c_void_p, ctypes.c_uint32, ctypes.c_wchar_p, ctypes.POINTER(ctypes.c_uint32))
    kernel.QueryFullProcessImageNameW.restype = ctypes.c_int
    for name in ('NtSuspendProcess', 'NtResumeProcess'):
        getattr(nt, name).argtypes = (ctypes.c_void_p,)
        getattr(nt, name).restype = ctypes.c_long
    handle = kernel.OpenProcess(0x0800 | 0x1000, False, process['ProcessId'])
    require(handle, 'Cannot open owned Supervisor for suspension')
    frozen = False
    try:
        buf = ctypes.create_unicode_buffer(32768)
        size = ctypes.c_uint32(len(buf))
        require(kernel.QueryFullProcessImageNameW(handle, 0, buf, ctypes.byref(size)), 'Cannot verify Supervisor image')
        require(Path(buf.value) == Path(process['ExecutablePath']) and supervisor_pid() == process, 'Supervisor changed before injection')
        require(nt.NtSuspendProcess(handle) == 0, 'NtSuspendProcess failed')
        frozen = True
        yield
    finally:
        try:
            if frozen and nt.NtResumeProcess(handle) != 0:
                raise Failure('Supervisor resume failed; explicitly restart the disposable Agent service')
        finally:
            kernel.CloseHandle(handle)


def silent_timeout(core, agent, node, record):
    before = detail(core, agent)
    c = before['connectivity']
    require(c['status'] == 'ONLINE', 'Agent must be ONLINE before suspension')
    process = supervisor_pid()
    rows = []
    with suspended(process):
        def probe():
            require(supervisor_pid() == process, 'Supervisor replaced during fault injection; test invalid')
            value = detail(core, agent)
            now = value['connectivity']
            require(value['trust_status'] == 'ACTIVE', 'Trust changed during timeout')
            rows.append(now)
            record('silent_timeout_samples', rows)
            if now['status'] == 'OFFLINE':
                require(now['last_seen_at'] and now['disconnected_at'], 'Timeout timestamps missing')
                # A final in-flight message may arrive immediately after suspend.
                elapsed = (timestamp(now['disconnected_at']) - timestamp(now['last_seen_at'])).total_seconds()
                require(89 <= elapsed <= 105, f'Timeout outside 90s + sweep/scheduling tolerance: {elapsed}s')
                require(len(rows) >= 2 and rows[-2]['last_seen_at'] == now['last_seen_at'], 'No stable silent interval')
                record('silent_timeout_seconds', elapsed)
                return now
            return None
        wait('silent heartbeat timeout', probe, seconds=115, interval=5)
    # No Restart-Service fallback here: that would conceal an auto-reconnect failure.
    after = wait('automatic reconnect after Supervisor resume', lambda: active(core, agent, node), seconds=180)
    require(timestamp(after['connectivity']['connected_at']) > timestamp(c['connected_at']), 'Automatic reconnect reused connection timestamp')
    record('automatic_reconnect', after['connectivity'])
