"""Publish the lab VIPs and submit real HTTP observations through the guest gateway."""
import base64
import errno
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import time

VIPS = {
    'l3b-demo': ('198.51.100.10', 'hash', '127.0.0.1'),
    'l3b-demo-v6-hash': ('2001:db8:10::10', 'hash', '[2001:db8:20::1]'),
    'l3b-demo-v6-wrr': ('2001:db8:10::11', 'wrr', '[2001:db8:20::2]'),
}
ALL_VIPS = {**VIPS, 'l3b-demo-v6-wlc': ('2001:db8:10::12', 'wlc', '[2001:db8:20::3]')}
REALS = [f'192.0.2.{i}' for i in range(11, 16)]


def cli(*args, document=None, timeout=None):
    with tempfile.NamedTemporaryFile(mode='w') as f:
        if document is not None:
            json.dump(document, f)
            f.flush()
            args += ('--file', f.name)
        command = [
            '/tmp/yanet/cli/yanet-cli-l3b', 'v2', *args, '--format', 'json',
            '--endpoint', 'grpcs://127.0.0.1:9443', '--ca', '/run/l3b/ca.pem',
            '--client-cert', '/run/l3b/l3b-operator.pem', '--client-key', '/run/l3b/l3b-operator.key',
        ]
        try:
            output = subprocess.check_output(command, timeout=timeout)
        except subprocess.CalledProcessError as error:
            raise SystemExit(error.output.decode()) from error
        return json.loads(output)


def create(kind, name, document=None):
    permit = cli('prepare-create', kind, name)
    command = 'vs' if kind == 'virtual-service' else kind
    cli(command, 'create', '--name', name, '--permit', permit['permit'], document=document)
    return {'name': name, 'incarnation': permit['planned_incarnation']}


def rpc(method, owner='checker', *, timeout=15, **body):
    if method == 'BatchUpdateRealServerState' and Path('/run/l3b/operator-mode').exists():
        raise RuntimeError('operational state belongs to the operator')
    output = subprocess.check_output(
        ['/run/l3b/guest', '-test.run=^Test_Lab_RPC$'],
        env=dict(os.environ, L3B_LAB_OWNER=owner, L3B_LAB_METHOD=method),
        input=json.dumps(body), text=True, timeout=timeout,
    )
    return json.loads(output.splitlines()[0])


def service_policies(timeout=10):
    return rpc('BatchGetServicePolicies', owner='acl-operator', names=['l3b-demo'], timeout=timeout)


def address(row):
    return socket.inet_ntoa(base64.b64decode(row['real']['key']['destination_address']))


def status(name, timeout=10):
    page = rpc('GetVirtualServiceStatus', name=name, timeout=timeout)['page']
    if not page['end'].get('complete') or sorted(map(address, page['reals'])) != REALS:
        raise ValueError('expected one complete five-real status page')
    return page


def now():
    return time.clock_gettime_ns(time.CLOCK_BOOTTIME) // 1000000


def health(name):
    page = status(name)
    weights = {}
    for row in page['reals']:
        index = REALS.index(address(row)) + 1
        endpoint = f'{VIPS[name][2]}:{18080 + index}'
        answer = subprocess.check_output(['ip', 'netns', 'exec', 'l3b-reals', 'curl', '--noproxy', '*',
                                          '-gfsS', '--max-time', '5', f'http://{endpoint}/'], text=True)
        if answer.strip() != f'real-{index} ({endpoint})':
            raise ValueError(answer)
        weights[address(row)] = row['configured_weight']
    update(page, weights, now() + 3600000)


def publish():
    state = cli('service', 'get', '--name', 'l3b-demo')
    if (state['source'], state['key'], state['revision']) != ('lab', 'http', '1') or not state['policy_token']:
        raise SystemExit('operator policy not confirmed')
    parent = dict(name='l3b-demo', incarnation=state['accepted']['incarnation'])
    created = []
    for name, (vip, scheduler, _) in VIPS.items():
        document = dict(parent=parent, key=dict(vip=vip, protocol='tcp', port=18080),
                        scheduler=scheduler, source_base_ipv4='192.0.2.1', encapsulation='ipip',
                        session_timeouts=dict(tcp=120000, tcp_time_wait=120000),
                        reals=dict(members=[dict(destination=ip, initial_weight=1, assignment_id=base64.b64encode(secrets.token_bytes(32)).decode()) for ip in REALS]))
        created.append(create('virtual-service', name, document))
    page = cli('vs', 'list', '--parent', parent['name'], '--parent-incarnation', parent['incarnation'])
    members = [dict(name=row['name'], incarnation=row['incarnation']) for row in page['members']
               if row['token'] and not row['retiring']]
    if (not page['complete'] or len(page['members']) != len(created)
            or members != sorted(created, key=lambda member: member['name'])):
        raise SystemExit(f"unexpected Service membership: {page}")
    link = dict(service=parent, membership_revision=page['membership_revision'])
    create('module-config', 'l3b-demo', dict(services=dict(members=[link])))
    for name in VIPS:
        health(name)


def state(name, destination, enabled):
    page = status(name)
    row = next(row for row in page['reals'] if address(row) == destination)
    real = dict(destination=destination, incarnation=row['real']['incarnation'])
    cli('vs', 'set-real-state', '--name', name, '--expected-token', page['accepted_token'],
        document=dict(targets=[dict(real=real, enabled=enabled)]), timeout=10)


def weights(name, *assignments):
    update(status(name), dict(item.split('=', 1) for item in assignments))


def update(page, weights, deadline=None):
    ref = page['vs']
    current = rpc('ListRealServerStates', vs=ref)
    if not current['end'].get('complete'):
        raise ValueError('incomplete real state page')
    rows = {address(row): row for row in current['states']}
    targets = []
    for ip, weight in weights.items():
        row = rows[ip]
        targets.append(dict(real=row['real'], assignment_id=row['assignment_id'], expected_token=row['token'],
                            sequence=int(row.get('sequence', 0)) + 1, weight=int(weight),
                            enabled=deadline is not None or row.get('enabled', False),
                            valid_until_ms=deadline if deadline is not None else row.get('valid_until_ms', 0)))
    result, = rpc('BatchUpdateRealServerState', groups=[dict(vs=ref, targets=targets)])['results']
    if result.get('error') or len(result.get('targets', [])) != len(targets) or not all(
            item.get('token') for item in result['targets']):
        raise RuntimeError(result)


def policy(name='l3b-demo'):
    ref = dict(source='lab', key='http')
    service_kind, l2, allow = 1, 1, 0
    permit = rpc('PrepareCreate', owner='l3b-operator', kind=service_kind, name=name)
    service = rpc('CreateService', owner='l3b-operator', name=name, policy_ref=ref, permit=permit['permit'])
    accepted = service['accepted']
    rule = dict(kind=l2, actions=[dict(kind=allow)])
    rpc('ApplyServicePolicy', owner='acl-operator', service=dict(name=name, incarnation=accepted['incarnation']),
        expected_token=accepted['token'], policy=dict(policy_ref=ref, revision='1', rules=[rule]))


def recovery_port(name):
    used = set()
    cursors = set()
    cursor = ''
    while True:
        page = rpc('ListSessions', name=name, cursor=cursor)['page']
        if page['vs']['name'] != name:
            raise ValueError('unexpected session owner')
        for record in page.get('records', []):
            port = record['key']['client_port']
            if type(port) is not int or not 0 <= port <= 65535:
                raise ValueError('invalid session port')
            used.add(port)
        cursor = page.get('next_cursor')
        if page.get('complete') is True and not cursor:
            break
        if not cursor or cursor in cursors or page.get('complete'):
            raise ValueError('invalid session continuation')
        cursors.add(cursor)

    # The guest allocates ephemeral ports starting at 10240.
    for port in range(9085, 10240):
        if port in used:
            continue
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            try:
                probe.bind(('', port))
            except OSError as error:
                if error.errno == errno.EADDRINUSE:
                    continue
                raise
            return port
    raise RuntimeError('no free port outside the session table')


def snapshot(name):
    page = status(name)
    vs, *groups = page['groups']
    counters = {v['metric']: v['packets'] for v in vs['values']}
    enabled = {}
    configured = {}
    selector = {}
    for row, group in zip(page['reals'], groups, strict=True):
        ip = address(row)
        enabled[ip] = row['effective_enabled']
        configured[ip] = row['configured_weight']
        selector[ip] = row['selector_weight']
        counters[ip] = next(v['packets'] for v in group['values'] if v['metric'] == 'forwarded')
    print(json.dumps(dict(
        enabled=[enabled[ip] for ip in REALS],
        weights=[configured[ip] for ip in REALS],
        selector_weights=[selector[ip] for ip in REALS],
        counters=counters,
    )))


if __name__ == '__main__':
    command, *args = sys.argv[1:]
    if Path('/run/l3b/operator-mode').exists():
        raise SystemExit('Use live.py or web.py in operator mode')
    if command == 'policy':
        policy(*args)
    elif command == 'publish':
        publish()
    elif command == 'snapshot':
        snapshot(*args)
    elif command == 'recovery-port':
        print(recovery_port(*args))
    elif command == 'health':
        health(*args)
    elif command in ('enable', 'disable'):
        state(*args, enabled=command == 'enable')
    elif command == 'weights':
        weights(*args)
    else:
        raise SystemExit('expected policy, publish, snapshot, recovery-port, health, enable, disable or weights')
