"""Interactive WRR walkthrough in the l3b-five-reals guest."""
import asyncio
from collections import deque
import fcntl
import os
import select
import signal
import subprocess
import sys
import termios
import time
import tty

import demo
import traffic


SERVICE = 'l3b-demo-v6-wrr'
VIP, _, LISTENER = demo.VIPS[SERVICE]
EQUAL = (1, 1, 1, 1, 1)
WEIGHTED = (10, 5, 3, 1, 1)
BATCH = 40
MINT, BLUE, GOLD, DIM, END = (
    ('\033[1;92m', '\033[1;96m', '\033[1;93m', '\033[90m', '\033[0m')
    if not os.getenv('NO_COLOR') else ('',) * 5
)


def rows():
    return sorted(demo.status(SERVICE)['reals'], key=demo.address)


def set_weights(weights):
    demo.weights(SERVICE, *(f'{ip}={weight}' for ip, weight in zip(demo.REALS, weights, strict=True)))


def fence(action, listener=LISTENER, index=1):
    # Match the selected listener after DNAT, including the direct checker in its namespace.
    subprocess.run(['ip', 'netns', 'exec', 'l3b-reals', 'ip6tables', '-w', '2',
                    action, 'INPUT', '-p', 'tcp', '-d', listener.strip('[]'), '--dport', str(18080 + index),
                    '-m', 'comment', '--comment', f'l3b-live-real-{index}', '-j', 'REJECT',
                    '--reject-with', 'tcp-reset'], check=True)


def sample(vip=VIP):
    return asyncio.run(traffic.measure(vip, 18080, BATCH, 8, 1))


def draw(state, counts, errors, rate, events):
    total = sum(counts)
    lines = [
        f'  {MINT}YANET₂{END}   /   L3 BALANCER                         {BLUE}LIVE  ·  QEMU{END}',
        f'  {DIM}{"─" * 70}{END}',
        '',
        f'  HTTP  ───►  [{VIP}]:18080  ───►  {BLUE}WRR{END}  ───►  5 reals',
        '',
        f'  {MINT}{total:>7,}{END} HTTP 200      {rate:5.0f} req/s      '
        f'{GOLD if errors else MINT}{errors:>5,}{END} errors   ·   this phase',
        '',
        f'  {DIM}REAL     CHECK   ADMIN   WT      HTTP    SHARE   DISTRIBUTION{END}',
    ]
    for i, (row, count) in enumerate(zip(state, counts, strict=True), 1):
        health = {True: 'UP', False: 'DOWN', None: '?'}[row.get('health_eligible')]
        admin = 'ON' if row.get('admin_enabled') else 'OFF'
        color = MINT if row.get('effective_enabled') else GOLD
        share = count / total if total else 0
        pct = f'{share:6.1%}' if total else '     —'
        lines.append(f'  real-{i}   {color}{health:7} {admin:5}{END} {row.get("configured_weight", 0):4}'
                     f' {count:9,}   {pct}   {color}{"█" * round(share * 22)}{END}')
    lines += ['', f'  {DIM}EVENTS   ·   direct HTTP checks, not operator quorum{END}']
    lines += [f'  {line}' for line in events] + [''] * (3 - len(events))
    lines += ['', f'  {BLUE}1{END} Equal     {BLUE}2{END} Weighted     {BLUE}3{END} Drain #1     '
              f'{GOLD}4{END} Isolate #1     {BLUE}5{END} Restore #1',
              f'  {BLUE}r{END} Reset     {BLUE}q{END} Quit & restore']
    print('\033[H' + '\033[K\n'.join(lines) + '\033[J', end='', flush=True)


def run():
    initial = rows()
    original = [row.get('configured_weight', 0) for row in initial]
    enabled = initial[0].get('admin_enabled', False)
    isolated = False
    events = deque(maxlen=3)

    def event(message):
        events.append(time.strftime('%H:%M:%S') + '   ' + message)

    def restore():
        nonlocal isolated
        if isolated:
            fence('-D')
            isolated = False
        demo.health(SERVICE)

    try:
        key = 'r'
        while key != 'q':
            if key:
                if key in 'r5':
                    restore()
                    demo.state(SERVICE, demo.REALS[0], True)
                    if key == 'r':
                        set_weights(EQUAL)
                    event('Fresh HTTP checks · real-1 enabled' + (' · equal weights' if key == 'r' else ''))
                elif key in '12':
                    weights = EQUAL if key == '1' else WEIGHTED
                    set_weights(weights)
                    event('Weights  ' + ' : '.join(map(str, weights)))
                elif key == '3':
                    demo.state(SERVICE, demo.REALS[0], False)
                    event('Drain · real-1 disabled for new flows')
                elif key == '4' and not isolated:
                    demo.state(SERVICE, demo.REALS[0], True)
                    fence('-I')
                    isolated = True
                    event('real-1 isolated · checking HTTP')
                    demo.health(SERVICE, allow_refused=True)
                    if rows()[0].get('health_eligible') is not False:
                        raise RuntimeError('real-1 did not become unhealthy')
                    event('real-1 check DOWN · admin still enabled')
                counts = [0] * 5
                errors = 0
                started = time.monotonic()
            tick = time.monotonic()
            batch = sample()
            counts = [a + b for a, b in zip(counts, batch['counts'], strict=True)]
            errors += batch['errors']
            rate = (sum(counts) + errors) / (time.monotonic() - started)
            draw(rows(), counts, errors, rate, events)
            key = ''
            if select.select([sys.stdin], [], [], max(0, tick + 0.5 - time.monotonic()))[0]:
                key = (os.read(sys.stdin.fileno(), 1) or b'q').decode('ascii', 'ignore')
                if key not in '12345rq':
                    key = ''
    finally:
        try:
            restore()
        finally:
            try:
                demo.state(SERVICE, demo.REALS[0], enabled)
            finally:
                set_weights(original)


if __name__ == '__main__':
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        sys.exit('Use an interactive guest shell: just lab --session l3b-demo shell')
    with open(__file__) as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            sys.exit('The WRR demo is already running')
        saved = termios.tcgetattr(sys.stdin)
        signal.signal(signal.SIGHUP, signal.default_int_handler)
        signal.signal(signal.SIGTERM, signal.default_int_handler)
        try:
            tty.setcbreak(sys.stdin.fileno())
            print('\033[?1049h\033[?25lRefreshing HTTP checks…', flush=True)
            run()
        finally:
            termios.tcsetattr(sys.stdin, termios.TCSADRAIN, saved)
            print('\033[?25h\033[?1049l', end='', flush=True)
