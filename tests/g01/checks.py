"""G01 API assertions; Core JSON envelopes are preserved for cursor checks."""
import datetime as dt
import time
import urllib.parse
import uuid

from support import Failure, json_request, require, wait
from run_d03 import ps, SERVICE


def utc():
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')


def timestamp(value):
    return dt.datetime.fromisoformat(value.replace('Z', '+00:00'))


def query(path, **params):
    return path + '?' + urllib.parse.urlencode(params)


def envelope(core, path):
    if time.monotonic() >= core.expiry - 30:
        core.auth('refresh', {'refresh_token': core.refresh})
    return json_request(core.base + path, token=core.token)


def pages(core, path, size_key='limit', size=1, **params):
    rows, seen = [], set()
    cursor = None
    for _ in range(200):
        q = {**params, size_key: size}
        if cursor is not None:
            q['cursor'] = cursor
        result = envelope(core, query(path, **q))
        pagination = result['pagination']
        require(pagination['type'] == 'cursor' and isinstance(result['data'], list), 'Bad cursor envelope')
        require(len(result['data']) <= size, 'Page exceeds limit')
        rows.extend(result['data'])
        cursor = pagination['next_cursor']
        if cursor is None:
            return rows
        require(cursor and cursor not in seen and result['data'], 'Repeated/empty cursor page')
        seen.add(cursor)
    raise Failure('Pagination exceeded safety bound')


def detail(core, agent):
    result = core.call('/fleet/agents/' + agent)
    require(result['agent_id'] == agent, 'Agent identity mismatch')
    return result


def association(core, aid):
    return core.call('/fleet/asset-associations/' + urllib.parse.quote(aid, safe=''))


def association_id(value):
    return value['asset_association']['asset_association_id']


def active(core, agent, node, old=None):
    value = detail(core, agent)
    if value['trust_status'] != 'ACTIVE' or value['connectivity']['status'] != 'ONLINE':
        return None
    if value['runtime']['freshness'] != 'FRESH' or value['health']['status'] != 'HEALTHY' or value['health']['freshness'] != 'FRESH':
        return None
    if not value.get('asset_association') or association_id(value) == old:
        return None
    require(value['node']['id'] == node and value['asset_association']['association_status'] == 'ACTIVE', 'Wrong active association')
    require(value['runtime']['hostname'] and value['runtime']['os'] == 'windows' and value['runtime']['architecture'], 'Missing Windows runtime evidence')
    require(value['runtime']['service_name'] == 'otelcol-contrib' and value['runtime']['service_version'] == '0.160.0', 'Wrong Collector identity')
    require(value['health']['source'] == 'OPAMP', 'Wrong health source')
    caps = value['capabilities']
    require(caps['health_reporting'] == {'support': 'SUPPORTED', 'server_enabled': True, 'available': True}, 'Health capability mismatch')
    require(caps['remote_configuration'] == {'support': 'SUPPORTED', 'server_enabled': False, 'available': False}, 'G01 remote config must not be enabled')
    require(caps['freshness'] == 'FRESH', 'Stale capabilities')
    return value


def inventory(core, value):
    agent = value['agent_id']
    node = value['node']['id']
    def has(**q):
        return any(x['agent_id'] == agent for x in pages(core, '/fleet/agents', size=25, **q))
    require(has(search=agent), 'List missing Agent ID')
    all_agents = [x['agent_id'] for x in pages(core, '/fleet/agents')]
    require(agent in all_agents and len(all_agents) == len(set(all_agents)), 'Agent list pagination missing/duplicate entries')
    require(has(search=value['runtime']['hostname']), 'Hostname search failed')
    require(has(trust_status='ACTIVE', connectivity_status='ONLINE', health_status='HEALTHY', node_id=node), 'Combined filter failed')
    require(not has(connectivity_status='OFFLINE', search=agent), 'OFFLINE filter returned ONLINE Agent')
    require(not has(search='g01-no-match-' + str(uuid.uuid4())), 'Negative search matched Agent')
    a = association(core, association_id(value))
    require(a['agent_id'] == agent and a['node_id'] == node and a['association_status'] == 'ACTIVE', 'Association detail mismatch')
    return {'association': a, 'agent_count': len(all_agents), 'multi_agent_public_pagination': len(all_agents) > 1}


def heartbeat(core, agent, value):
    c = value['connectivity']
    def advance():
        now = detail(core, agent)['connectivity']
        require(now['status'] == 'ONLINE' and now['connected_at'] == c['connected_at'], 'Heartbeat changed active connection')
        return now if timestamp(now['last_seen_at']) > timestamp(c['last_seen_at']) else None
    return wait('native heartbeat advance', advance, seconds=95)


def disconnect_and_persist(core, agent, node, compose, record):
    before = detail(core, agent)
    ps(f'$ErrorActionPreference="Stop"; Stop-Service {SERVICE}')
    try:
        stopped = wait('graceful OFFLINE', lambda: offline(core, agent, 'ACTIVE'), seconds=45)
        require(stopped['connectivity']['disconnected_at'], 'Missing disconnected_at')
        record('graceful_disconnect', stopped['connectivity'])
        compose('restart', 'fleet-manager')
        def unknown():
            current = detail(core, agent)
            require(current['connectivity']['status'] != 'ONLINE', 'Fake ONLINE after restart')
            if current['connectivity']['status'] != 'UNKNOWN':
                return None
            return current
        after = wait('Fleet restarted with UNKNOWN connectivity', unknown)
        require(after['trust_status'] == 'ACTIVE' and association_id(after) == association_id(before), 'Restart changed trust or association')
        for field in ('hostname', 'os', 'architecture', 'service_name', 'service_version', 'observed_at'):
            require(after['runtime'][field] == stopped['runtime'][field], 'Persisted runtime changed: ' + field)
        require(after['health']['observed_at'] == stopped['health']['observed_at'] and after['health']['last_reported_status'] == stopped['health']['last_reported_status'], 'Persisted health changed')
        require(after['connectivity']['last_seen_at'] == stopped['connectivity']['last_seen_at'], 'Last seen lost on restart')
        def stale():
            value = detail(core, agent)
            require(value['connectivity']['status'] == 'UNKNOWN', 'Unexpected connectivity without Agent')
            if value['runtime']['freshness'] != 'STALE' or value['health']['freshness'] != 'STALE':
                return None
            require(value['health']['status'] == 'UNKNOWN' and not value['capabilities']['health_reporting']['available'], 'Stale health or capability treated as live')
            return value
        record('persisted_observation', wait('observation staleness', stale, seconds=240))
    finally:
        ps(f'$ErrorActionPreference="Stop"; Start-Service {SERVICE}')
    restored = wait('native reconnect', lambda: active(core, agent, node))
    require(association_id(restored) == association_id(before) and timestamp(restored['connectivity']['connected_at']) > timestamp(before['connectivity']['connected_at']), 'Reconnect changed association or reused connection timestamp')
    record('reconnected', restored)


def offline(core, agent, trust):
    value = detail(core, agent)
    require(value['trust_status'] == trust, 'Unexpected trust status')
    return value if value['connectivity']['status'] == 'OFFLINE' else None


def unlink(core, aid, agent, record, prefix=''):
    receipt = core.call('/fleet/asset-associations/' + urllib.parse.quote(aid, safe='') + '/unlink', method='POST', expected=202)
    op = receipt['operation_id']
    record(prefix + 'unlink_operation_id', op)
    require(receipt['asset_association_id'] == aid and receipt['status'] == 'ACCEPTED', 'Unlink receipt mismatch')
    def complete():
        value = core.call('/fleet/operations/' + op)
        require(value['status'] not in ('REJECTED', 'REQUIRES_ATTENTION', 'FAILED'), 'Unlink failed; inspect operation ID')
        return value if value['status'] == 'COMPLETED' else None
    value = wait('unlink operation completion', complete)
    require(value['type'] == 'AGENT_UNLINK' and value['target']['id'] == aid and value['error'] is None, 'Unlink operation mismatch')
    a = association(core, aid)
    require(a['association_status'] == 'REVOKED' and a['revoked_at'] and a['revocation_operation_id'] == op, 'Revocation receipt mismatch')
    def revoked():
        result = detail(core, agent)
        return result if result['trust_status'] == 'REVOKED' and result['connectivity']['status'] == 'OFFLINE' else None
    current = wait('revoked and proactively disconnected', revoked, seconds=30)
    require(current['health']['status'] == 'UNKNOWN' and not current['capabilities']['health_reporting']['available'], 'Revoked health still available')
    record(prefix + 'revoked_association', a)
    return op


def history(core, agent, node, old, new, operation):
    rows = pages(core, '/fleet/asset-associations', agent_id=agent)
    ids = [x['asset_association_id'] for x in rows]
    require(len(ids) == len(set(ids)) and old in ids and new in ids, 'Association pagination missing/duplicate entries')
    require(all(x['agent_id'] == agent for x in rows), 'Association history scope leak')
    by_id = {x['asset_association_id']: x for x in rows}
    require(by_id[old]['association_status'] == 'REVOKED' and by_id[old]['revocation_operation_id'] == operation, 'Previous association changed')
    require(by_id[new]['node_id'] == node and by_id[new]['association_status'] == 'ACTIVE', 'Replacement association mismatch')
    require(sum(x['association_status'] == 'ACTIVE' for x in rows) == 1, 'Expected exactly one active association')
    def audit():
        events = pages(core, '/audit/events', size_key='page_size', size=10, agent_id=agent)
        expected = {(old, 'agent_management.fleet_enrollment.synchronized'), (old, 'agent_management.fleet_binding.revoked'), (new, 'agent_management.fleet_enrollment.synchronized')}
        matches = [e for e in events if (e['resource']['id'], e['action']) in expected]
        if len(matches) != 3:
            return None
        require({(e['resource']['id'], e['action']) for e in matches} == expected, 'Audit lifecycle incomplete/duplicated')
        for event in matches:
            changes = {x['field']: x.get('after') for x in event['changes']}
            require(changes['agent_id'] == agent and changes['node_id'] == node, 'Audit event identity mismatch')
            if event['action'].endswith('.revoked'):
                require(event['actor']['type'] == 'user' and changes['revocation_operation_id'] == operation, 'Audit revoke attribution mismatch')
            else:
                require(event['actor']['type'] == 'service', 'Audit enrollment attribution mismatch')
        return matches
    return {'associations': rows, 'audit': wait('audit lifecycle events', audit)}
