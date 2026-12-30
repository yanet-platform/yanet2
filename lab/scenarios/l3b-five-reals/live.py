"""Interactive WRR walkthrough in the l3b-five-reals guest."""
import asyncio
from collections import deque
from contextlib import redirect_stderr, suppress
import fcntl
import io
import os
from pathlib import Path
import select
import signal
import subprocess
import sys
import termios
import time
import tty

import adapter
import demo
import traffic


SERVICE = 'l3b-demo-v6-wrr'
VIP, _, LISTENER = demo.VIPS[SERVICE]
EQUAL = (1, 1, 1, 1, 1)
WEIGHTED = (10, 5, 3, 1, 1)
TERMINAL_FENCE = Path('/run/l3b/terminal-fence')
BATCH = 40
MINT, BLUE, GOLD, DIM, END = (
    ('\033[1;92m', '\033[1;96m', '\033[1;93m', '\033[90m', '\033[0m')
    if not os.getenv('NO_COLOR') else ('',) * 5
)


def rows():
    return sorted(adapter.display_status(SERVICE)['reals'], key=demo.address)


def set_weights(weights):
    adapter.weights(SERVICE, weights)


def fence(action, listener=LISTENER, index=1):
    # OUTPUT on lo sees direct checks, never forwarded client connections.
    command = ['ip', 'netns', 'exec', 'l3b-reals', 'ip6tables', '-w', '2',
               action, 'OUTPUT', '-o', 'lo', '-p', 'tcp', '-d', listener.strip('[]'),
               '--dport', str(18080 + index), '-m', 'comment', '--comment', f'l3b-live-real-{index}',
               '-j', 'REJECT', '--reject-with', 'tcp-reset']
    if action == '-C':
        result = subprocess.run(command, capture_output=True, timeout=4)
        if result.returncode not in (0, 1):
            result.check_returncode()
        return result.returncode == 0
    subprocess.run(command, check=True, timeout=4)


def release_terminal():
    if not TERMINAL_FENCE.exists():
        return
    if fence('-C'):
        fence('-D')
    TERMINAL_FENCE.unlink(missing_ok=True)


def drain():
    adapter.state(SERVICE, demo.REALS[0], False)
    release_terminal()
    observed(SERVICE, 1, True)


def isolate():
    if not fence('-C'):
        TERMINAL_FENCE.touch()
        fence('-I')
    observed(SERVICE, 1, False)
    adapter.state(SERVICE, demo.REALS[0], True)


def observed(service, index, healthy):
    expected = adapter.current()['weights'][service][index - 1] if healthy else None

    def matches(rows):
        row = rows[index - 1]
        return (row.get('health_eligible') is healthy
                and (not healthy or row.get('configured_weight') == expected)
                and row.get('effective_enabled') == (healthy and row.get('admin_enabled', False)))

    adapter.wait(service, matches, fresh=True)


def sample(vip=VIP, *, concurrency=8):
    with redirect_stderr(io.StringIO()):
        return asyncio.run(traffic.measure(vip, 18080, BATCH, concurrency, 1))


def has_checks(state):
    return any(row.get('health_eligible') is not None for row in state)


def draw(state, counts, errors, rate, events, current):
    total = sum(counts)
    label = 'LIVE' if has_checks(state) else 'STALE'
    lines = [
        f'  {MINT}YANET₂{END}   /   L3 BALANCER · rev {current["revision"]}            {BLUE}{label}  ·  QEMU{END}',
        f'  {DIM}{"─" * 70}{END}',
        '',
        f'  HTTP  ───►  [{VIP}]:18080  ───►  {BLUE}WRR{END}  ───►  5 reals',
        '',
        f'  {MINT}{total:>7,}{END} HTTP 200      {rate:5.0f} req/s      '
        f'{GOLD if errors else MINT}{errors:>5,}{END} errors   ·   this phase',
        '',
        f'  {DIM}REAL     CHECK   ADMIN REQ/DP    HTTP    SHARE   DISTRIBUTION{END}',
    ]
    for i, (row, count) in enumerate(zip(state, counts, strict=True), 1):
        health = {True: 'UP', False: 'DOWN', None: 'STALE'}[row.get('health_eligible')]
        admin = 'ON' if row.get('admin_enabled') else 'OFF'
        color = DIM if row.get('effective_enabled') is None else MINT if row['effective_enabled'] else GOLD
        share = count / total if total else 0
        pct = f'{share:6.1%}' if total else '     —'
        requested = current['weights'][SERVICE][i - 1]
        lines.append(f'  real-{i}   {color}{health:7} {admin:5}{END} {requested:3}/{row["configured_weight"]:<3}'
                     f' {count:9,}   {pct}   {color}{"█" * round(share * 22)}{END}')
    lines += ['', f'  {DIM}EVENTS   ·   standalone HTTP checker · operator admission{END}']
    lines += [f'  {line}' for line in events] + [''] * (3 - len(events))
    lines += ['', f'  {BLUE}1{END} Equal     {BLUE}2{END} Weighted     {BLUE}3{END} Drain #1     '
              f'{GOLD}4{END} Isolate #1     {BLUE}5{END} Restore #1',
              f'  {BLUE}r{END} Reset     {BLUE}q{END} Quit & restore']
    print('\033[H' + '\033[K\n'.join(lines) + '\033[J', end='', flush=True)


def expire_display(signum=None, frame=None):
    with suppress(OSError):
        os.write(sys.stdout.fileno(), b'\033[H\033[JSTALE - waiting for current checks...')


def run():
    initial = rows()
    original = adapter.current()['weights'][SERVICE]
    if os.path.exists('/run/l3b/web-lease'):
        sys.exit('Close the web dashboard and wait for probe cleanup')
    if not TERMINAL_FENCE.exists() and fence('-C'):
        sys.exit('Existing WRR real-1 filter is not owned by this terminal')
    enabled = initial[0].get('admin_enabled', False)
    healthy = initial[0].get('health_eligible')
    if not has_checks(initial) or not adapter.valid_ms(initial):
        sys.exit('STALE - waiting for current checks')
    events = deque(maxlen=3)

    def event(message):
        events.append(time.strftime('%H:%M:%S') + '   ' + message)

    try:
        if not healthy:
            release_terminal()
        key = 'r' if healthy else '1'
        while key != 'q':
            if key:
                if key in 'r5':
                    release_terminal()
                    adapter.state(SERVICE, demo.REALS[0], True)
                    observed(SERVICE, 1, True)
                    if key == 'r':
                        set_weights(EQUAL)
                    event('real-1 enabled' + (' · equal weights' if key == 'r' else ''))
                elif key in '12':
                    weights = EQUAL if key == '1' else WEIGHTED
                    set_weights(weights)
                    event('Weights  ' + ' : '.join(map(str, weights)))
                elif key == '3':
                    drain()
                    event('Drain · real-1 disabled for new flows')
                elif key == '4':
                    isolate()
                    event('real-1 check DOWN · admin still enabled')
                counts = [0] * 5
                errors = 0
                started = time.monotonic()
            tick = time.monotonic()
            batch = sample()
            counts = [a + b for a, b in zip(counts, batch['counts'], strict=True)]
            errors += batch['errors']
            rate = (sum(counts) + errors) / (time.monotonic() - started)
            current = adapter.current()
            state = rows()
            signal.setitimer(signal.ITIMER_REAL, 0)
            if adapter.valid_ms(state):
                draw(state, counts, errors, rate, events, current)
            remaining = adapter.valid_ms(state)
            if remaining:
                signal.setitimer(signal.ITIMER_REAL, remaining / 1000)
            else:
                expire_display()
            key = ''
            if select.select([sys.stdin], [], [], max(0, tick + 0.5 - time.monotonic()))[0]:
                key = (os.read(sys.stdin.fileno(), 1) or b'q').decode('ascii', 'ignore')
                if key != 'q' and (key not in '12345r' or not has_checks(state) or not adapter.valid_ms(state)):
                    key = ''
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        with suppress(OSError):
            expire_display()
        try:
            release_terminal()
        finally:
            try:
                adapter.state(SERVICE, demo.REALS[0], enabled)
            finally:
                set_weights(original)
                if healthy:
                    observed(SERVICE, 1, True)


if __name__ == '__main__':
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        sys.exit('Use an interactive guest shell: just lab --session l3b-live shell')
    with open(__file__) as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            sys.exit('The WRR demo is already running')
        signal.signal(signal.SIGALRM, expire_display)
        saved = termios.tcgetattr(sys.stdin)
        signal.signal(signal.SIGHUP, signal.default_int_handler)
        signal.signal(signal.SIGTSTP, signal.default_int_handler)
        signal.signal(signal.SIGTERM, signal.default_int_handler)
        try:
            tty.setcbreak(sys.stdin.fileno())
            print('\033[?1049h\033[?25lReading operator status…', flush=True)
            run()
        finally:
            termios.tcsetattr(sys.stdin, termios.TCSADRAIN, saved)
            print('\033[?25h\033[?1049l', end='', flush=True)
