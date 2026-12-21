"""One bounded web interaction, executed in the guest by the lab dev server."""
from contextlib import ExitStack, redirect_stderr
import fcntl
import io
import json
import sys

import demo
import live


def probe(service, listener, index, fail):
    # Each health view replaces all five observations. Reapply the other failures for this check only.
    with ExitStack() as cleanup:
        for row in demo.status(service)['reals']:
            real = demo.REALS.index(demo.address(row)) + 1
            reject = fail if real == index else row.get('health_eligible') is False
            if reject:
                live.fence('-I', listener, real)
                cleanup.callback(live.fence, '-D', listener, real)
        demo.health(service, allow_refused=True)


def run(scheduler, action, index, weight):
    service = 'l3b-demo-v6-' + scheduler
    vip, _, listener = demo.ALL_VIPS[service]
    destination = demo.REALS[index - 1]
    if action in ('enable', 'drain'):
        demo.state(service, destination, action == 'enable')
    elif action == 'weight':
        demo.weights(service, f'{destination}={weight}')
    elif action in ('equal', 'weighted', 'reset'):
        weights = live.WEIGHTED if action == 'weighted' else live.EQUAL
        demo.weights(service, *(f'{ip}={w}' for ip, w in zip(demo.REALS, weights, strict=True)))
        if action == 'reset':
            for row in demo.status(service)['reals']:
                if not row.get('admin_enabled'):
                    demo.state(service, demo.address(row), True)
            demo.health(service)
    elif action in ('fail', 'restore'):
        probe(service, listener, index, action == 'fail')
    elif action == 'check':
        demo.health(service)
    elif action != 'sample':
        raise ValueError(action)

    # Lab exec merges stderr into the JSON response. Errors are counted in the batch.
    with redirect_stderr(io.StringIO()):
        batch = live.sample(vip)
    page = demo.status(service)
    rows = {}
    for row, group in zip(page['reals'], page['groups'][1:], strict=True):
        packets = next(v['packets'] for v in group['values'] if v['metric'] == 'forwarded')
        rows[demo.address(row)] = dict(admin=row.get('admin_enabled', False),
                                       health=row.get('health_eligible'),
                                       enabled=row.get('effective_enabled'),
                                       weight=row['configured_weight'], selector=row.get('selector_weight'),
                                       packets=str(packets))
    wlc = page['vs_state'].get('wlc', {})
    print(json.dumps(dict(**batch, vip=vip, freshness=wlc.get('freshness'),
                          reals=[dict(ip=ip, **rows[ip]) for ip in demo.REALS])))


if __name__ == '__main__':
    with open('/tmp/yanet/l3b-demo/live.py') as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            sys.exit('Stop the terminal demo before starting the web demo')
        run(sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4]))
