"""Observe fresh connections independently of BIRD and listener controls."""
import collections
import errno
import http.client
import os
import subprocess
import sys
import threading
import time

sys.path.insert(0, "/tmp/yanet/l3b-demo")
import demo

vips = ("198.51.100.10", "2001:db8:10::10", "2001:db8:10::11")


def request(vip):
    conn = http.client.HTTPConnection(vip, 18080, timeout=1)
    try:
        conn.request("GET", "/")
        response = conn.getresponse()
        if response.status != 200:
            return f"HTTP-{response.status}"
        body = response.read().decode().strip()
        for i in range(1, 6):
            addr = ("127.0.0.1", "[2001:db8:20::1]", "[2001:db8:20::2]")[vips.index(vip)]
            if body == f"real-{i} ({addr}:{18080+i})":
                return f"real-{i}"
        return "unexpected-body"
    except (OSError, http.client.HTTPException, UnicodeDecodeError) as exc:
        if isinstance(exc, OSError) and exc.errno == errno.ENETUNREACH:
            return "Network is unreachable"
        if isinstance(exc, ConnectionRefusedError):
            return "Connection refused"
        if isinstance(exc, TimeoutError):
            return "timed out"
        return type(exc).__name__
    finally:
        conn.close()


def traffic(vip, counts):
    while True:
        counts[request(vip)] += 1
        time.sleep(0.15)


def output(*args):
    return subprocess.check_output(args, text=True, timeout=5)


def routes():
    rib = output("birdc", "-s", "/run/peer-ha.ctl", "show route")
    for vip in vips:
        family = "6" if ":" in vip else "4"
        prefix = vip + ("/128" if family == "6" else "/32")
        learned = any(line.startswith(prefix + " ") and "[ha" + family + " " in line
                      for line in rib.splitlines())
        kernel = output("ip", "-" + family, "route", "show", "exact", prefix)
        yield vip, learned, kernel.strip()


states = {}


def gateway():
    while True:
        for name in demo.VIPS:
            try:
                rows = sorted(demo.status(name)["reals"], key=demo.address)
                state = {
                    field: [r.get(field, False if field == "admin_enabled" else None) for r in rows]
                    for field in ("health_eligible", "admin_enabled", "selector_weight")
                }
            except (OSError, ValueError, KeyError, http.client.HTTPException, subprocess.SubprocessError) as exc:
                state = None
                if not sys.stdout.isatty():
                    print(name, "gateway unavailable:", exc)
            states[demo.VIPS[name][0]] = state
            if not sys.stdout.isatty():
                print(name, "reals 1-5:", state)
        time.sleep(3)


def dashboard():
    print("Manual BIRD | one-shot demo health | operator, Monalive, quorum and announcer pending")
    totals = {vip: collections.Counter() for vip in vips}
    for vip, counts in totals.items():
        threading.Thread(target=traffic, args=(vip, counts), daemon=True).start()
    lost = {}
    tty = sys.stdout.isatty()
    recovery = {}
    while True:
        lines = ["YANET L3B  |  manual eBGP  |  one-shot health  |  cumulative HTTP"]
        for vip, learned, kernel in routes():
            counts = totals[vip].copy()
            successes = sum(counts[f"real-{i}"] for i in range(1, 6))
            errors = counts.total() - successes
            if not tty:
                print(f"{time.monotonic():.2f} {vip} peer={learned} kernel={kernel or '-'} "
                      f"ok={successes} lost={errors} {dict(counts)}")
            if not kernel:
                start = lost[vip][0] if vip in lost else time.monotonic()
                lost[vip] = (start, successes)
            elif vip in lost and successes > lost[vip][1]:
                start, _ = lost.pop(vip)
                recovery[vip] = f"{time.monotonic()-start:.2f}s"
                if not tty:
                    print(f"{vip} HTTP recovery observed after {recovery[vip]}")
            if tty:
                lines.append(f"{vip:17} BGP={'UP' if learned else 'DOWN'} FIB={'UP' if kernel else 'DOWN'} "
                             f"OK={successes} ERR={errors} last recovery={recovery.get(vip, '-')}")
                lines.append("  REAL    HEALTH ADMIN WEIGHT   RESPONSES   SHARE")
                state = states.get(vip)
                for i in range(5):
                    count = counts[f"real-{i+1}"]
                    share = count / max(successes, 1)
                    health, admin, weight = (["?" if v[i] is None else v[i] for v in state.values()]
                                             if state else ["?"] * 3)
                    lines.append(f"  real-{i+1}  {health!s:6} {admin!s:5} {weight!s:6} {count:11} "
                                 f"{share:7.1%}  {'█' * round(share*20)}")
        if tty:
            print("\033[H\033[2J" + "\n".join(lines), flush=True)
        time.sleep(0.5)


if __name__ == "__main__":
    # Keep Gateway reads in the original network namespace.
    if len(sys.argv) == 1:
        threading.Thread(target=gateway, daemon=True).start()
    with open("/run/netns/client", "rb") as ns:
        os.setns(ns.fileno(), os.CLONE_NEWNET)
    if len(sys.argv) == 1:
        dashboard()
    else:
        up = sys.argv[1] == "up"
        deadline = time.monotonic() + 45
        while True:
            rows = list(routes())
            if all(learned == up and (("dev kni0" in kernel and "proto bird" in kernel)
                                      if up else not kernel) for _, learned, kernel in rows):
                results = [request(v) for v in vips]
                print(rows, results)
                if all(r.startswith("real-") if up else r == "Network is unreachable" for r in results):
                    break
            if time.monotonic() > deadline:
                raise SystemExit(f"convergence failed: {rows}")
            time.sleep(0.5)
