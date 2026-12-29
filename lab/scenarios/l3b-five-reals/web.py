"""One bounded web interaction, executed in the guest by the lab dev server."""
import fcntl
import json
from pathlib import Path
import signal
import subprocess
import sys

import adapter
import demo
import live


LEASE = Path('/run/l3b/web-lease')


def probes():
    for _, _, listener in list(demo.ALL_VIPS.values())[1:]:
        for i in range(1, 6):
            yield listener, i


def renew(deadline=None):
    now = demo.now()
    if deadline is not None and now >= int(LEASE.read_text() or 0):
        cleanup()
        raise RuntimeError('probe lease expired during exchange')
    if deadline is None or now < deadline:
        LEASE.write_text(str(now + 30000))


def cleanup():
    if LEASE.exists() and demo.now() >= int(LEASE.read_text() or 0):
        failed = []
        for listener, i in probes():
            try:
                if live.fence('-C', listener, i):
                    live.fence('-D', listener, i)
            except subprocess.SubprocessError:
                failed.append((listener, i))
        if failed:
            raise RuntimeError(f'probe cleanup incomplete: {failed}')
        LEASE.unlink()


def reset(service, listener):
    failed = []
    for i, ip in enumerate(demo.REALS, 1):
        try:
            if live.fence('-C', listener, i):
                live.fence('-D', listener, i)
        except subprocess.SubprocessError:
            failed.append(f'probe {i}')
        try:
            demo.state(adapter.physical(service), ip, True)
        except (Exception, SystemExit):
            failed.append(f'admin {i}')
    try:
        adapter.weights(service, live.EQUAL)
    except (Exception, SystemExit) as error:
        failed.append(f'weights: {error}')
    if failed:
        raise RuntimeError('partial reset: ' + ', '.join(failed))
    adapter.wait(service, lambda rows: all(row.get('admin_enabled') and row.get('health_eligible')
                                           and row.get('effective_enabled') and row.get('configured_weight') == 1
                                           for row in rows), fresh=True)


def probe(service, listener, index, fail):
    blocked = live.fence('-C', listener, index)
    if blocked != fail:
        if fail and not LEASE.exists():
            renew()
        live.fence('-I' if fail else '-D', listener, index)
    live.observed(service, index, not fail)


def run(scheduler, action, index, weight):
    service = 'l3b-demo-v6-' + scheduler
    vip, _, listener = demo.ALL_VIPS[service]
    destination = demo.REALS[index - 1]
    global stage
    stage = 'revision'
    data = adapter.current()
    stage = 'mutation'
    if action in ('enable', 'drain'):
        adapter.state(service, destination, action == 'enable')
    elif action == 'weight':
        stage = 'weights'
        weights = data['weights'][service]
        weights[index - 1] = weight
        adapter.weights(service, weights)
    elif action == 'reset':
        stage = 'reset'
        reset(service, listener)
    elif action in ('equal', 'weighted'):
        stage = 'weights'
        adapter.weights(service, live.WEIGHTED if action == 'weighted' else live.EQUAL)
    elif action in ('fail', 'restore'):
        stage = 'probe'
        probe(service, listener, index, action == 'fail')
    elif action != 'sample':
        raise ValueError(action)

    stage = 'traffic'
    batch = live.sample(vip, concurrency=live.BATCH)
    stage = 'revision'
    data = adapter.current()
    stage = 'status'
    page = adapter.display_status(service)
    rows = {}
    for row, group in zip(page['reals'], page['groups'][1:], strict=True):
        packets = next(v['packets'] for v in group['values'] if v['metric'] == 'forwarded')
        ip = demo.address(row)
        i = demo.REALS.index(ip)
        rows[ip] = dict(admin=row.get('admin_enabled', False), health=row.get('health_eligible'),
                        enabled=row.get('effective_enabled'), blocked=live.fence('-C', listener, i + 1),
                        weight=data['weights'][service][i], selector=row.get('selector_weight'),
                        packets=str(packets))
    wlc = page['vs_state'].get('wlc', {})
    observed_at = demo.now()
    valid_ms = adapter.valid_ms(page['reals'])
    print(json.dumps(dict(**batch, validMs=valid_ms, vip=vip,
                          freshness=wlc.get('freshness'), revision=data['revision'],
                          reals=[dict(ip=ip, **rows[ip]) for ip in demo.REALS])))
    return observed_at + valid_ms if all(row['health'] is not None for row in rows.values()) else 0


def exchange(scheduler, action, index, weight):
    cleanup()
    deadline = run(scheduler, action, index, weight)
    if LEASE.exists():
        if action in ('restore', 'reset', 'fail') and not any(
                live.fence('-C', listener, i) for listener, i in probes()):
            LEASE.unlink()
        else:
            renew(deadline)


if __name__ == '__main__':
    periodic = sys.argv[1:] == ['cleanup']
    with open(live.__file__) as lock, open(__file__) as timer:
        try:
            if periodic:
                fcntl.flock(timer, fcntl.LOCK_EX | fcntl.LOCK_NB)
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            if periodic:
                sys.exit(0)
            try:
                fcntl.flock(timer, fcntl.LOCK_SH | fcntl.LOCK_NB)
            except BlockingIOError:
                sys.exit('lab-stage:cleanup Probe cleanup in progress')
            sys.exit('lab-stage:lock Another demo holds the guest lock')
        signal.alarm(90)
        if live.TERMINAL_FENCE.exists():
            live.release_terminal()
        if periodic:
            cleanup()
        else:
            stage = 'guest'
            try:
                exchange(sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4]))
            except (Exception, SystemExit):
                print(f'lab-stage:{stage}', file=sys.stderr)
                raise
