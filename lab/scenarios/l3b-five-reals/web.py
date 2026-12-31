"""One bounded web interaction, executed in the guest by the lab dev server."""
from contextlib import suppress
import fcntl
import json
from pathlib import Path
import signal
import subprocess
import sys
import time
import uuid

import adapter
import demo
import live


LEASE = Path('/run/l3b/web-lease')
JOB = Path('/run/l3b/web-change.json')


def probes():
    for _, _, listener in list(demo.ALL_VIPS.values())[1:]:
        for i in range(1, 6):
            yield listener, i


def renew(deadline=None, *, read_only=False):
    now = demo.now()
    if deadline is not None and now >= int(LEASE.read_text() or 0):
        if read_only:
            return
        cleanup()
        raise RuntimeError('probe lease expired during exchange')
    if deadline is None or now < deadline:
        temp = LEASE.with_suffix('.tmp')
        temp.write_text(str(now + 30000))
        temp.replace(LEASE)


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


def run(scheduler, action, index, weight, *, verify_only=False):
    service = 'l3b-demo-v6-' + scheduler
    vip, _, listener = demo.ALL_VIPS[service]
    destination = demo.REALS[index - 1]
    global stage
    job = current_job() if action == 'sample' else None
    if action != 'sample':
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

    if verify_only:
        stage = 'verification'
        adapter.current()
        reals = adapter.display_status(service)['reals']
        if len(reals) != len(demo.REALS) or any(row.get('health_eligible') is None for row in reals):
            return 0
        now = demo.now()
        return now + adapter.valid_ms(reals)

    stage = 'traffic'
    batch = live.sample(vip, concurrency=live.BATCH)
    # The operator can confirm new weights before the guest replaces its snapshot.
    for attempt in range(4):
        try:
            stage = 'revision'
            data = adapter.current()
            stage = 'status'
            page = adapter.display_status(service)
            if job and job['state'] == 'running':
                stage = 'revision'
                adapter.verify(data['identity'], data['revision'])
            break
        except adapter.RevisionMismatch:
            if not job or job['state'] != 'running':
                raise
            if attempt == 3:
                pending = current_job()
                if pending and pending['state'] != 'failed':
                    print(json.dumps(job))
                    return 0
                raise
            time.sleep(0.05)
    stage = 'status'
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
    print(json.dumps(dict(**batch, validMs=valid_ms, vip=vip, job=job,
                          freshness=wlc.get('freshness'), revision=data['revision'],
                          reals=[dict(ip=ip, **rows[ip]) for ip in demo.REALS])))
    return observed_at + valid_ms if all(row['health'] is not None for row in rows.values()) else 0


def exchange(scheduler, action, index, weight, *, verify_only=False):
    global stage
    stage = 'cleanup'
    # Serialize lease updates with concurrent samples, not the whole mutation.
    with open(adapter.__file__) as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        cleanup()
        if verify_only and action == 'fail' and not LEASE.exists():
            job = current_job()
            if job and job.get('leased'):
                save_job(dict(job, leased=False))
    filters = action in ('restore', 'reset', 'fail')
    try:
        deadline = run(scheduler, action, index, weight, verify_only=verify_only)
    except (Exception, SystemExit):
        if filters:
            with suppress(Exception, SystemExit):
                reconcile(filters, None)
        raise
    stage = 'cleanup'
    reconcile(filters, deadline)


def reconcile(filters, deadline):
    with open(adapter.__file__) as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if LEASE.exists():
            if filters and not any(live.fence('-C', listener, i) for listener, i in probes()):
                LEASE.unlink()
            elif deadline is not None:
                renew(deadline)


def sustain(deadline):
    if not deadline or not LEASE.exists():
        return
    with open(adapter.__file__) as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        job = current_job()
        if job and job['state'] == 'running' and job.get('leased') and LEASE.exists():
            renew(deadline, read_only=True)


def save_job(job):
    temp = JOB.with_suffix('.tmp')
    temp.write_text(json.dumps(job))
    temp.replace(JOB)


def current_job():
    if not JOB.exists():
        return None
    job = json.loads(JOB.read_text())
    if job['state'] == 'running' and demo.now() >= job['until']:
        job.update(state='failed', stage='timeout')
    return job


def start_change(args):
    job = current_job()
    if job and job['state'] == 'running':
        sys.exit('lab-stage:lock Change in progress')
    job = dict(id=uuid.uuid4().hex, state='running', until=demo.now() + 95000,
               leased=LEASE.exists() and demo.now() < int(LEASE.read_text() or 0))
    save_job(job)
    try:
        subprocess.run(['systemd-run', '--no-block', '--quiet', '--collect', f"--unit=l3b-live-change-{job['id']}",
                        '--property=RuntimeMaxSec=90', sys.executable, '-B', __file__,
                        'change', job['id'], *args], check=True, timeout=1)
    except (OSError, subprocess.SubprocessError):
        save_job(dict(id=job['id'], state='failed', stage='launch'))
        raise
    print(json.dumps(dict(id=job['id'], state='running')))


def change(token, args):
    job = current_job()
    if not job or job['id'] != token or job['state'] != 'running':
        sys.exit('Change superseded')
    remaining = job['until'] - demo.now()
    if remaining <= 0:
        sys.exit('Change expired')
    signal.setitimer(signal.ITIMER_REAL, min(90, remaining / 1000))
    try:
        exchange(args[0], args[1], int(args[2]), int(args[3]), verify_only=True)
    except (Exception, SystemExit):
        if demo.now() < job['until']:
            save_job(dict(id=token, state='failed', stage=stage))
        raise
    else:
        if demo.now() < job['until']:
            save_job(dict(id=token, state='done'))
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)


def main(args):
    global stage
    periodic = args == ['cleanup']
    worker = args[0] == 'change'
    sampling = not periodic and not worker and args[1] == 'sample'
    stage = 'guest'
    signal.alarm(90)
    with open(live.__file__) as lock, open(__file__) as timer:
        read_only = False
        # Only the change worker shares the terminal lock with read-only bursts.
        try:
            if periodic:
                fcntl.flock(timer, fcntl.LOCK_EX | fcntl.LOCK_NB)
            fcntl.flock(lock, fcntl.LOCK_SH if worker else fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            if periodic:
                return
            try:
                fcntl.flock(timer, fcntl.LOCK_SH | fcntl.LOCK_NB)
            except BlockingIOError:
                sys.exit('lab-stage:cleanup Probe cleanup in progress')
            if not sampling:
                sys.exit('lab-stage:lock Another demo holds the guest lock')
            try:
                fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
            except BlockingIOError:
                sys.exit('lab-stage:lock Another demo holds the guest lock')
            read_only = True
        job = current_job() if sampling else None
        if job and job['state'] == 'running':
            read_only = True
        if not worker and not read_only and live.TERMINAL_FENCE.exists():
            live.release_terminal()
        try:
            if read_only:
                sustain(run(args[0], 'sample', 1, 1))
            elif periodic:
                cleanup()
            elif worker:
                change(args[1], args[2:])
            elif sampling:
                exchange(args[0], 'sample', 1, 1)
                if job and job['state'] == 'failed':
                    JOB.unlink(missing_ok=True)
            else:
                start_change(args)
        except (Exception, SystemExit) as error:
            if sampling and isinstance(error, adapter.RevisionMismatch):
                job = current_job()
                if job and job['state'] == 'failed' and job['stage'] in ('weights', 'reset', 'verification', 'timeout'):
                    print(json.dumps(job))
                    return
            print(f'lab-stage:{stage}', file=sys.stderr)
            raise


if __name__ == '__main__':
    main(sys.argv[1:])
