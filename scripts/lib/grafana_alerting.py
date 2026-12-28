import base64
import json
import os
import re
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

import yaml

from deployment import request, wait


def _auth_header(settings: dict) -> str:
    token = (settings.get('GRAFANA_API_TOKEN') or '').strip()
    if token:
        return f'Bearer {token}'
    user = (settings.get('GRAFANA_ADMIN_USER') or 'admin').strip() or 'admin'
    password = (settings.get('GRAFANA_ADMIN_PASSWORD') or '').strip()
    encoded = base64.b64encode(f'{user}:{password}'.encode('utf-8')).decode('ascii')
    return f'Basic {encoded}'


def _parse_duration_seconds(raw: object, default: int = 60) -> int:
    if isinstance(raw, (int, float)):
        return max(10, int(raw))
    if not isinstance(raw, str):
        return default
    text = raw.strip().lower()
    m = re.fullmatch(r'([0-9]+)(s|m|h)', text)
    if not m:
        return default
    val = int(m.group(1))
    unit = m.group(2)
    if unit == 'm':
        val *= 60
    elif unit == 'h':
        val *= 3600
    return max(10, val)


def _grafana_call(
    base_url: str,
    path: str,
    auth: str,
    *,
    method: str = 'GET',
    payload: object = None,
    disable_provenance: bool = False,
    org_id: int | None = None,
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
    if org_id is not None:
        headers['X-Grafana-Org-Id'] = str(org_id)
    req = urllib.request.Request(
        f'{base_url}{path}',
        data=data,
        headers=headers,
        method=method,
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        raw = resp.read().decode('utf-8')
        return json.loads(raw) if raw else None


def _ensure_folder(base_url: str, auth: str, title: str, org_id: int | None = None) -> str:
    folders = _grafana_call(base_url, '/api/folders', auth, org_id=org_id) or []
    for folder in folders:
        if folder.get('title') == title and folder.get('uid'):
            return str(folder['uid'])
    created = _grafana_call(
        base_url,
        '/api/folders',
        auth,
        method='POST',
        payload={'title': title},
        org_id=org_id,
    )
    return str(created['uid'])


def _sync_group_interval(
    base_url: str,
    auth: str,
    folder_uid: str,
    group_name: str,
    desired_interval_seconds: int,
    org_id: int,
) -> None:
    encoded_folder = urllib.parse.quote(folder_uid, safe='')
    encoded_group = urllib.parse.quote(group_name, safe='')
    path = f'/api/v1/provisioning/folder/{encoded_folder}/rule-groups/{encoded_group}'
    try:
        current_group = _grafana_call(base_url, path, auth, org_id=org_id)
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            return
        raise
    if not isinstance(current_group, dict):
        return
    if int(current_group.get('interval') or 0) == desired_interval_seconds:
        return
    updated_group = dict(current_group)
    updated_group['interval'] = desired_interval_seconds
    _grafana_call(
        base_url,
        path,
        auth,
        method='PUT',
        payload=updated_group,
        disable_provenance=True,
        org_id=org_id,
    )


def seed_grafana_alert_rules(root: Path, settings: dict) -> None:
    seed_file = root / 'configs/observability/grafana/seed-alerting/rules.yaml'
    if not seed_file.exists():
        return

    explicit_base = (settings.get('GRAFANA_BASE_URL') or '').strip().rstrip('/')
    port = settings.get('GRAFANA_PORT', '13000')
    base_url = explicit_base or f'http://127.0.0.1:{port}'
    wait('Grafana health', lambda: request(f'{base_url}/api/health'))

    auth = _auth_header(settings)
    doc = yaml.safe_load(seed_file.read_text(encoding='utf-8')) or {}
    groups = doc.get('groups') or []

    for group in groups:
        org_id = int(group.get('orgId') or 1)
        folder_title = group.get('folder') or 'AR-IMMS Alerts'
        folder_uid = _ensure_folder(base_url, auth, folder_title, org_id=org_id)
        group_name = group.get('name') or 'ar-imms-baseline-rules'
        interval_seconds = _parse_duration_seconds(group.get('interval'), default=60)

        existing = (
            _grafana_call(
                base_url,
                '/api/v1/provisioning/alert-rules',
                auth,
                org_id=org_id,
            )
            or []
        )
        existing_by_uid = {item['uid']: item for item in existing if item.get('uid')}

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
            if rule.get('keep_firing_for'):
                payload['keep_firing_for'] = rule['keep_firing_for']

            try:
                _grafana_call(
                    base_url,
                    '/api/v1/provisioning/alert-rules',
                    auth,
                    method='POST',
                    payload=payload,
                    disable_provenance=True,
                    org_id=org_id,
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

        _sync_group_interval(
            base_url,
            auth,
            folder_uid,
            group_name,
            interval_seconds,
            org_id,
        )


if __name__ == '__main__':
    infra_root = Path(__file__).resolve().parents[2]
    env_settings = {
        key: os.environ[key]
        for key in (
            'GRAFANA_BASE_URL',
            'GRAFANA_PORT',
            'GRAFANA_API_TOKEN',
            'GRAFANA_ADMIN_USER',
            'GRAFANA_ADMIN_PASSWORD',
        )
        if key in os.environ
    }
    seed_grafana_alert_rules(infra_root, env_settings)
