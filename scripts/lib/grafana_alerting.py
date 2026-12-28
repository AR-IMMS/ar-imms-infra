import base64
import json
import urllib.error
import urllib.request
from pathlib import Path

import yaml

from deployment import request, wait


def _auth_header(settings: dict) -> str:
    user = settings.get('GRAFANA_ADMIN_USER', 'admin') or 'admin'
    password = settings.get('GRAFANA_ADMIN_PASSWORD', '')
    token = base64.b64encode(f'{user}:{password}'.encode('utf-8')).decode('ascii')
    return f'Basic {token}'


def _grafana_call(
    base_url: str,
    path: str,
    auth: str,
    *,
    method: str = 'GET',
    payload: object = None,
    disable_provenance: bool = False,
):
    headers = {
        'Accept': 'application/json',
        'Authorization': auth,
    }
    data = None
    if payload is not None:
        headers['Content-Type'] = 'application/json'
        data = json.dumps(payload).encode('utf-8')
    if disable_provenance:
        headers['X-Disable-Provenance'] = 'true'
    req = urllib.request.Request(
        f'{base_url}{path}',
        data=data,
        headers=headers,
        method=method,
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        raw = resp.read().decode('utf-8')
        return json.loads(raw) if raw else None


def _ensure_folder(base_url: str, auth: str, title: str) -> str:
    folders = _grafana_call(base_url, '/api/folders', auth) or []
    for folder in folders:
        if folder.get('title') == title and folder.get('uid'):
            return str(folder['uid'])
    created = _grafana_call(
        base_url,
        '/api/folders',
        auth,
        method='POST',
        payload={'title': title},
    )
    return str(created['uid'])


def seed_grafana_alert_rules(root: Path, settings: dict) -> None:
    seed_file = root / 'configs/observability/grafana/seed-alerting/rules.yaml'
    if not seed_file.exists():
        return

    port = settings.get('GRAFANA_PORT', '13000')
    base_url = f'http://127.0.0.1:{port}'
    wait('Grafana health', lambda: request(f'{base_url}/api/health'))

    auth = _auth_header(settings)
    doc = yaml.safe_load(seed_file.read_text(encoding='utf-8')) or {}
    groups = doc.get('groups') or []

    existing = _grafana_call(base_url, '/api/v1/provisioning/alert-rules', auth) or []
    existing_by_uid = {item['uid']: item for item in existing if item.get('uid')}

    for group in groups:
        folder_title = group.get('folder') or 'AR-IMMS Alerts'
        folder_uid = _ensure_folder(base_url, auth, folder_title)
        group_name = group.get('name') or 'ar-imms-baseline-rules'
        org_id = int(group.get('orgId') or 1)

        for rule in group.get('rules') or []:
            uid = rule.get('uid')
            if not uid:
                continue
            current = existing_by_uid.get(uid)
            if current:
                if current.get('provenance') == 'file':
                    print(
                        f'WARN: Grafana rule {uid} still has provenance=file from an older volume; '
                        'recreate grafana-data volume to make it editable via API.'
                    )
                continue
            payload = {
                'uid': uid,
                'orgID': org_id,
                'folderUID': folder_uid,
                'ruleGroup': group_name,
                'title': rule['title'],
                'condition': rule['condition'],
                'data': rule['data'],
                'noDataState': rule.get('noDataState', 'NoData'),
                'execErrState': rule.get('execErrState', 'Error'),
                'for': rule.get('for', '1m'),
                'annotations': rule.get('annotations') or {},
                'labels': rule.get('labels') or {},
                'isPaused': bool(rule.get('isPaused', False)),
            }
            try:
                _grafana_call(
                    base_url,
                    '/api/v1/provisioning/alert-rules',
                    auth,
                    method='POST',
                    payload=payload,
                    disable_provenance=True,
                )
                existing_by_uid[uid] = payload
            except urllib.error.HTTPError as exc:
                detail = exc.read().decode('utf-8', errors='replace')
                if exc.code == 409:
                    existing_by_uid[uid] = payload
                    continue
                raise RuntimeError(
                    f'Failed seeding Grafana alert rule {uid} ({exc.code}): {detail[:300]}'
                ) from exc
