"""Single writer for complete four-VIP operator snapshots in the live guest."""
import base64
import hashlib
import ipaddress
import json
from pathlib import Path
import signal
import subprocess
import time

import demo


CLIENT = '/run/l3b/l3b-lab'
SCHEDULERS = {'wrr': 1, 'hash': 2, 'wlc': 3}
APPLY_OK = 1
UP, DOWN = 1, 2
CURRENT = Path('/run/l3b/applied.json')
POLICY = dict(source='slb', key='web')
RULE = 'add allow tcp from any to any 18080'
# The ACL revision covers the length-prefixed rule and its empty counter.
REVISION = hashlib.sha256(len(RULE).to_bytes(8, 'big') + RULE.encode() + bytes(8)).hexdigest()


def operator(method, **body):
    return json.loads(subprocess.check_output(
        [CLIENT, method, '127.0.0.1:8099'], input=json.dumps(body).encode(), timeout=40))


def encoded(ip):
    return base64.b64encode(ipaddress.ip_address(ip).packed).decode()


def snapshot(weights):
    services = []
    if weights.keys() != demo.ALL_VIPS.keys():
        raise ValueError('incomplete VIP set')
    for name, (vip, scheduler, listener) in demo.ALL_VIPS.items():
        members = []
        for i, (ip, weight) in enumerate(zip(demo.REALS, weights[name], strict=True), 1):
            if type(weight) is not int or not 1 <= weight <= 100:
                raise ValueError('expected weight in 1..100')
            probe = dict(protocol=2, endpoint_ip=listener.strip('[]'), endpoint_port=18080 + i,
                         source_ip='::' if ':' in vip else '0.0.0.0', interval_ms=1000, retry_delay_ms=100,
                         retries=0, connect_timeout_ms=200, check_timeout_ms=500, http_path='/', http_status=200)
            members.append(dict(key=dict(destination_address=encoded(ip)), weight=weight, probe=probe))
        services.append(dict(service_name='l3b-demo', key=dict(vip=encoded(vip), protocol=1, port=18080),
                             scheduler=SCHEDULERS[scheduler], encapsulation=1, quorum=1,
                             source_base_ipv4=encoded('192.0.2.1'), max_session_slots=32768,
                             wlc_power=1 if scheduler == 'wlc' else 0, reals=dict(members=members)))
    return dict(virtual_services=services, policies=[dict(service_name='l3b-demo', ref=POLICY)])


class RevisionMismatch(RuntimeError):
    pass


def verify(identity, revision):
    status = operator('GetStatus')
    if any(status.get(k) != v for k, v in identity.items()):
        raise RuntimeError(f'expected {identity}, got {status}')
    if any(status.get(k) != int(revision) for k in ('accepted_revision', 'applied_revision')):
        raise RevisionMismatch(f'expected {identity} revision {revision}, got {status}')


def current():
    data = json.loads(CURRENT.read_text())
    verify(data['identity'], data['revision'])
    return data


def apply(identity, revision, weights):
    # Defer terminal shutdown until recovery can read the confirmed revision.
    previous = signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGHUP, signal.SIGTERM, signal.SIGINT, signal.SIGTSTP})
    try:
        reply = operator('ApplyConfig', **identity, revision=int(revision), snapshot=snapshot(weights))
        if reply.get('apply_status') != APPLY_OK or reply.get('accepted_revision') != int(revision):
            raise RuntimeError(f'operator refused revision {revision}: {reply}')
        verify(identity, revision)
        temp = CURRENT.with_suffix('.tmp')
        temp.write_text(json.dumps(dict(identity=identity, revision=revision, weights=weights)))
        temp.replace(CURRENT)
    finally:
        signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def physical(name):
    return demo.ALL_VIPS[name][0].replace(':', '_') + '-tcp-18080'


def budget(end, limit):
    if end is None:
        return limit
    remaining = end - time.monotonic()
    if remaining <= 0:
        raise TimeoutError('convergence deadline expired')
    return min(limit, remaining)


def status(name, end=None):
    return demo.status(physical(name), timeout=budget(end, 10))


def checker_snapshot(end):
    try:
        batch = json.loads(subprocess.check_output(
            [CLIENT, 'WatchHealth', '169.254.90.2:8098'], stderr=subprocess.PIPE, timeout=budget(end, 2)))
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
        return {}
    if not (batch.get('snapshot_begin') and batch.get('snapshot_end') and batch.get('epoch')):
        return {}
    now = demo.now()
    checks = {}
    for state in batch['states']:
        completed = state.get('completed_at_ms', 0)
        success = state.get('last_success_at_ms', 0)
        cycle = state.get('cycle_budget_ms', 0)
        # Match the probe's 1 s interval, 500 ms timeout and 4 s delivery allowance.
        deadline = completed + min(cycle, 1500) + 4000
        if (state.get('health') in (UP, DOWN) and state.get('completed_cycles', 0) > 0
                and not state.get('removed') and cycle > 0 and 0 < completed <= now
                and 0 <= success <= completed and (state['health'] != UP or success == completed)
                and now < deadline):
            checks[state['id']] = (state['health'] == UP, deadline, state.get('weight'))
    return checks


def display_status(name, end=None):
    page = status(name, end)
    confirmed = {}
    if not subprocess.run(['systemctl', 'is-active', '--quiet', 'l3b-live-checker'], timeout=budget(end, 3)).returncode:
        states = demo.rpc('ListRealServerStates', vs=page['vs'], timeout=budget(end, 10))
        if states['end'].get('complete'):
            checks = checker_snapshot(end)
            for state in states.get('states', []):
                check = base64.b64decode(state.get('assignment_id', '')).decode('ascii')
                confirmed[state['real']['incarnation']] = checks.get(check)
    now = demo.now()
    for row in page['reals']:
        if ((row.get('health_eligible') or row.get('effective_enabled'))
                and int(row.get('deadline_ms') or 0) <= now):
            row['health_eligible'] = row['effective_enabled'] = None
        if row.get('effective_enabled') is None:
            row['selector_weight'] = None
        check = confirmed.get(row['real']['incarnation']) if confirmed else None
        if check and check[0] is row.get('health_eligible') and check[1] > now:
            row['checker_deadline_ms'], row['checker_weight'] = check[1:]
        else:
            row['health_eligible'] = None
    return page


def valid_ms(rows):
    now = demo.now()
    deadline = now + 3000
    for row in rows:
        if row.get('health_eligible') or row.get('effective_enabled'):
            deadline = min(deadline, int(row.get('deadline_ms') or 0))
        if row.get('health_eligible') is not None:
            deadline = min(deadline, row['checker_deadline_ms'])
    return max(0, deadline - now)


def wait(name, predicate, timeout=15, *, fresh=False):
    end = time.monotonic() + timeout
    while True:
        rows = sorted((display_status if fresh else status)(name, end)['reals'], key=demo.address)
        matched = predicate(rows) and (not fresh or valid_ms(rows) > 0)
        remaining = end - time.monotonic()
        if remaining <= 0 or (not matched and remaining <= 0.2):
            raise TimeoutError(f'{name}: {rows}; inspect WatchHealth and journalctl '
                               '-u l3b-live-checker -u l3b-live-operator')
        if matched:
            return
        time.sleep(0.2)


def state(name, destination, enabled):
    demo.state(physical(name), destination, enabled)
    index = demo.REALS.index(destination)

    def confirmed(rows):
        row = rows[index]
        return (row.get('admin_enabled', False) == enabled and row.get('health_eligible') is not None
                and row.get('effective_enabled') == (enabled and row['health_eligible']))

    wait(name, confirmed, fresh=True)


def weights(name, values):
    data = current()
    data['weights'][name] = list(values)
    apply(data['identity'], str(int(data['revision']) + 1), data['weights'])
    # A closed real keeps its last dataplane weight until it recovers.
    wait(name, lambda rows: all(row.get('checker_weight') == value
                                and (row['health_eligible'] is False or row['configured_weight'] == value)
                                for row, value in zip(rows, values, strict=True)), fresh=True)


def submit_policy():
    end = time.monotonic() + 15
    while True:
        result = subprocess.run(['/run/l3b/acl-submit', '--service', RULE], capture_output=True,
                                text=True, timeout=budget(end, 15))
        if not result.returncode:
            return
        if time.monotonic() + 0.2 >= end:
            raise RuntimeError(f'ACL submission failed: {result.stderr}; inspect journalctl -u l3b-live-acl')
        time.sleep(0.2)


def adopted(reply):
    services = reply.get('services') or []
    policy = services[0] if len(services) == 1 else {}
    return (reply.get('adoption') == 1 and reply.get('cohort') and reply.get('target_publication')
            and policy.get('name') == 'l3b-demo' and policy.get('policy_ref') == POLICY
            and policy.get('kind') == 2 and policy.get('revision') == REVISION
            and all(policy.get(field) for field in ('policy_token', 'policy_publication', 'policy_digest')))


def wait_policy():
    end = time.monotonic() + 20
    reply = None
    while True:
        try:
            reply = demo.service_policies(timeout=budget(end, 10))
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as error:
            print(f'ACL readback failed: {error.output}', flush=True)
        else:
            if adopted(reply) and time.monotonic() < end:
                print('ACL adopted:', json.dumps(reply), flush=True)
                return
        if time.monotonic() + 0.2 >= end:
            raise TimeoutError(f'ACL slb/web not adopted: {reply}; inspect journalctl -u l3b-live-acl')
        time.sleep(0.2)


def start():
    for attempt in range(30):
        try:
            status = operator('GetStatus')
            break
        except subprocess.CalledProcessError:
            if attempt == 29:
                raise
            time.sleep(0.2)
    if (not status.get('epoch') or not status.get('instance')
            or status.get('accepted_revision') is not None or status.get('applied_revision') is not None):
        raise RuntimeError(f'expected a fresh operator: {status}')
    submit_policy()
    apply(dict(instance=status['instance'], epoch=status['epoch']), '1', {n: [1] * 5 for n in demo.ALL_VIPS})
    wait_policy()
    for name in demo.ALL_VIPS:
        wait(name, lambda rows: all(r.get('effective_enabled') and r.get('health_eligible')
                                    and r.get('configured_weight') == 1 for r in rows), fresh=True)
    print(json.dumps(current()))


if __name__ == '__main__':
    start()
