"""Publish the lab VIPs and submit real HTTP observations through the guest gateway."""
import base64
import json
import socket
import ssl
import subprocess
import sys
import tempfile
import time
import urllib.request

VIPS = {
    'l3b-demo': ('198.51.100.10', 'hash', '127.0.0.1'),
    'l3b-demo-v6-hash': ('2001:db8:10::10', 'hash', '[2001:db8:20::1]'),
    'l3b-demo-v6-wrr': ('2001:db8:10::11', 'wrr', '[2001:db8:20::2]'),
}
ALL_VIPS = {**VIPS, 'l3b-demo-v6-wlc': ('2001:db8:10::12', 'wlc', '[2001:db8:20::3]')}
REALS = [f'192.0.2.{i}' for i in range(11, 16)]


def cli(*args, document=None):
    with tempfile.NamedTemporaryFile(mode='w') as f:
        if document is not None:
            json.dump(document, f)
            f.flush()
            args += ('--file', f.name)
        try:
            output = subprocess.check_output(['/tmp/yanet/cli/yanet-cli-l3b', 'v2', *args, '--format', 'json'])
        except subprocess.CalledProcessError as error:
            raise SystemExit(error.output.decode()) from error
        return json.loads(output)


def create(kind, name, document=None):
    operator = ('--endpoint', 'grpcs://127.0.0.1:9443', '--ca', '/run/l3b/ca.pem',
                '--client-cert', '/run/l3b/l3b-operator.pem', '--client-key', '/run/l3b/l3b-operator.key')
    permit = cli('prepare-create', kind, name, *operator)
    command = 'vs' if kind == 'virtual-service' else kind
    cli(command, 'create', '--name', name, '--permit', permit['permit'], *operator, document=document)
    return {'name': name, 'incarnation': permit['planned_incarnation']}


def rpc(method, **body):
    context = ssl.create_default_context(cafile='/run/l3b/ca.pem')
    context.load_cert_chain('/run/l3b/checker.pem', '/run/l3b/checker.key')
    url = 'https://127.0.0.1:8443/api/modules.l3b.controlplane.l3bpb.v2.L3bService/' + method
    request = urllib.request.Request(url, json.dumps(body).encode(), {'Content-Type': 'application/json'})
    with urllib.request.urlopen(request, context=context, timeout=10) as response:
        return json.load(response)


def address(row):
    return socket.inet_ntoa(base64.b64decode(row['real']['key']['destination_address']))


def status(name):
    page = rpc('GetVirtualServiceStatus', name=name)['page']
    if not page['end'].get('complete') or sorted(map(address, page['reals'])) != REALS:
        raise ValueError('expected one complete five-real status page')
    return page


def encoded(value):
    return base64.b64encode(value.encode()).decode()


def now():
    return time.clock_gettime_ns(time.CLOCK_BOOTTIME) // 1000000


def health(name, *, allow_refused=False):
    page = status(name)
    header = dict(assignment_id=encoded(name), activation_id=page['vs_state']['health_activation_id'])
    stream = rpc('OpenHealthStream', **header)
    header.update(stream_id=stream['stream_id'], seq=1, config_revision=encoded('v2'))
    checks = []
    for row in page['reals']:
        index = REALS.index(address(row)) + 1
        endpoint = f'{ALL_VIPS[name][2]}:{18080 + index}'
        started = now()
        try:
            answer = subprocess.check_output(['ip', 'netns', 'exec', 'l3b-reals', 'curl', '--noproxy', '*',
                                              '-gfsS', '--max-time', '5', f'http://{endpoint}/'],
                                             text=True, stderr=subprocess.PIPE)
        except subprocess.CalledProcessError as error:
            if not allow_refused or error.returncode != 7:
                raise
            success = False
        else:
            if answer.strip() != f'real-{index} ({endpoint})':
                raise ValueError(answer)
            success = True
        checks.append(dict(vs=page['vs'], real=row['real'], checker_id=encoded('http'),
                           probe_id=encoded(f'{started}-{index}'), probe_started_ms=started,
                           probe_completed_ms=now(), success=success))
    rpc('SubmitHealthView', context=header, checks=checks)


def publish(vips=VIPS):
    state = cli('service', 'get', '--name', 'l3b-demo')
    if (state['source'], state['key'], state['revision']) != ('lab', 'http', '1') or not state['policy_token']:
        raise SystemExit('operator policy not confirmed')
    parent = dict(name='l3b-demo', incarnation=state['accepted']['incarnation'])
    created = []
    for name, (vip, scheduler, _) in vips.items():
        document = dict(parent=parent, key=dict(vip=vip, protocol='tcp', port=18080),
                        scheduler=scheduler, source_base_ipv4='192.0.2.1', encapsulation='ipip',
                        session_timeouts=dict(tcp=120000, tcp_time_wait=120000),
                        reals=dict(members=dict(items=[dict(destination=ip, initial_weight=1) for ip in REALS])))
        created.append(create('virtual-service', name, document))
    page = cli('vs', 'list', '--parent', parent['name'], '--parent-incarnation', parent['incarnation'])
    if not page['complete'] or page['members'] != sorted(created, key=lambda member: member['name']) or page['retiring']:
        raise SystemExit(f"unexpected Service membership: {page}")
    link = dict(service=parent, membership_revision=page['membership_revision'])
    create('module-config', 'l3b-demo', dict(services=dict(members=dict(items=[link]))))
    for name in vips:
        health(name)


def state(name, destination, enabled):
    page = status(name)
    row = next(row for row in page['reals'] if address(row) == destination)
    real = dict(destination=destination, incarnation=row['real']['incarnation'])
    cli('vs', 'set-real-state', '--name', name, '--expected-token', page['accepted_token'],
        document=dict(targets=[dict(real=real, enabled=enabled)]))


def weights(name, *assignments):
    page = status(name)
    targets = []
    for assignment in assignments:
        destination, value = assignment.split('=', 1)
        row = next(row for row in page['reals'] if address(row) == destination)
        targets.append(dict(
            real=dict(destination=destination, incarnation=row['real']['incarnation']),
            weight=int(value),
        ))
    cli('vs', 'set-real-weight', '--name', name, '--expected-token', page['accepted_token'],
        document=dict(targets=targets))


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
    if command == 'publish':
        publish(ALL_VIPS if args == ['--wlc'] else VIPS)
    elif command == 'snapshot':
        snapshot(*args)
    elif command == 'health':
        health(*args)
    elif command in ('enable', 'disable'):
        state(*args, enabled=command == 'enable')
    elif command == 'weights':
        weights(*args)
    else:
        raise SystemExit('expected publish, snapshot, health, enable, disable or weights')
