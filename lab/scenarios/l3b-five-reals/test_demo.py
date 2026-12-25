import asyncio
from concurrent.futures import ThreadPoolExecutor
import io
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import demo
import live
import traffic
import web


HERE = Path(__file__).resolve().parent
BODY = b"real-1 (127.0.0.1:18081)\n"
OK = b"HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n" % len(BODY) + BODY


class Live(unittest.TestCase):
    def test_refused_listener_only_reports_down_in_live_drill(self):
        page = dict(vs={}, vs_state={'health_activation_id': 'active'},
                    reals=[{'real': {'key': {'destination_address': 'wAACCw=='}}}])
        with patch.object(demo, 'status', return_value=page), \
                patch.object(demo, 'rpc', return_value={'stream_id': 'stream'}) as rpc, \
                patch('subprocess.check_output', side_effect=subprocess.CalledProcessError(7, 'curl')):
            with self.assertRaises(subprocess.CalledProcessError):
                demo.health(live.SERVICE)
            self.assertEqual(rpc.call_count, 1)
            demo.health(live.SERVICE, allow_refused=True)
            self.assertIs(rpc.call_args.kwargs['checks'][0]['success'], False)

    def test_web_probe_preserves_other_failures(self):
        rows = [dict(ip=ip, health_eligible=True) for ip in reversed(demo.REALS)]
        blocked = set()

        def fence(action, listener, index):
            ip = demo.REALS[index - 1]
            if action == '-I':
                blocked.add(ip)
            else:
                blocked.remove(ip)

        def health(service, *, allow_refused):
            for row in rows:
                row['health_eligible'] = row['ip'] not in blocked

        first, third = demo.REALS[0], demo.REALS[2]
        with patch.object(demo, 'status', return_value=dict(reals=rows)), \
                patch.object(demo, 'address', side_effect=lambda row: row['ip']), \
                patch.object(live, 'fence', side_effect=fence), patch.object(demo, 'health', side_effect=health):
            for index, fail, expected in [(1, True, {first}), (3, True, {first, third}), (1, False, {third})]:
                web.probe(live.SERVICE, live.LISTENER, index, fail)
                self.assertFalse(blocked)
                self.assertEqual({row['ip'] for row in rows if not row['health_eligible']}, expected)

    def test_interrupt_during_failure_restores_listener_admin_and_weights(self):
        initial = [dict(configured_weight=i, admin_enabled=False) for i in range(1, 6)]
        with patch.object(live, 'rows', return_value=initial), \
                patch.object(live, 'sample', return_value=dict(counts=[8] * 5, errors=0)), \
                patch.object(live, 'draw'), patch('select.select', return_value=([1], [], [])), \
                patch('os.read', return_value=b'4'), patch.object(sys, 'stdin'), \
                patch.object(live, 'fence') as fence, patch.object(demo, 'state') as state, \
                patch.object(live, 'set_weights') as weights, \
                patch.object(demo, 'health', side_effect=[None, KeyboardInterrupt, None]):
            with self.assertRaises(KeyboardInterrupt):
                live.run()
            self.assertEqual([call.args[0] for call in fence.call_args_list], ['-I', '-D'])
            state.assert_called_with(live.SERVICE, demo.REALS[0], False)
            weights.assert_called_with([1, 2, 3, 4, 5])


class Traffic(unittest.TestCase):
    def test_invalid_workload(self):
        for args in ("0 1 1", "1 0 1", "1 -1 1", "1 1 0", "1 1 nan", "1 1 inf"):
            with self.subTest(args=args):
                result = subprocess.run(
                    [sys.executable, "-B", HERE / "traffic.py", "127.0.0.1", "1", *args.split()],
                    capture_output=True, timeout=2)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(result.stdout)

    def test_known_vip_requires_matching_listener(self):
        expanded = ("2001:0db8:0010:0000:0000:0000:0000:0011", "wrr", "[2001:db8:20::2]")
        for vip, _, listener in (*demo.ALL_VIPS.values(), expanded):
            good = f"real-1 ({listener}:18081)\n".encode()
            other = BODY if good != BODY else b"real-1 ([2001:db8:20::2]:18081)\n"
            with patch.object(traffic, "send_one", side_effect=[good, other]), \
                    patch("sys.stderr", io.StringIO()):
                report = asyncio.run(traffic.measure(vip, 18080, 2, 1, 1))
            self.assertEqual(report["errors"], 1)

    def test_completed_responses_and_tty_progress(self):
        replies = [OK, BODY, OK.replace(b"200", b"500"), OK[:-1],
                   OK.replace(b"real-1", b"real-9"), OK.replace(b"18081", b"18082"),
                   OK.replace(b"(", b"!"), OK.replace(b"Content", b"Transfer-Encoding: identity\r\nContent"),
                   OK.replace(b"Content", b"X-Pad: " + b"x" * 8192 + b"\r\nContent"), OK]
        with socket.create_server(("127.0.0.1", 0)) as server, ThreadPoolExecutor(1) as pool:
            server.settimeout(3)

            def serve():
                with server.accept()[0] as first, server.accept()[0] as second:
                    for client in (first, second):
                        client.settimeout(2)
                        client.recv(4096)
                    second.sendall(OK.replace(b"real-1", b"real-2").replace(b"18081", b"18082"))
                    first.sendall(OK)
                for index, reply in enumerate(replies):
                    with server.accept()[0] as client:
                        client.settimeout(2)
                        client.recv(4096)
                        if index == len(replies) - 1:
                            try:
                                for chunk in (reply[:10], reply[10:20], reply[20:]):
                                    client.sendall(chunk)
                                    time.sleep(0.15)
                            except (BrokenPipeError, ConnectionResetError):
                                pass
                        else:
                            client.sendall(reply)

            future = pool.submit(serve)
            master, slave = os.openpty()
            try:
                command = [sys.executable, "-B", HERE / "traffic.py", "127.0.0.1",
                           str(server.getsockname()[1])]
                result = subprocess.run(command + ["2", "2"], stdout=subprocess.PIPE,
                                        stderr=slave, timeout=4, check=True)
                os.set_blocking(master, False)
                self.assertIn(b"progress:", os.read(master, 4096))
                report = json.loads(result.stdout)
                self.assertEqual(report["counts"], [1, 1, 0, 0, 0])
                self.assertEqual(report["errors"], 0)
                result = subprocess.run(command + [str(len(replies)), "1", "0.25"],
                                        capture_output=True, timeout=4, check=True)
            finally:
                os.close(master)
                os.close(slave)
                future.result(timeout=5)
        report = json.loads(result.stdout)
        self.assertEqual(report["counts"], [1, 0, 0, 0, 0])
        self.assertEqual(report["total"], len(replies))
        self.assertEqual(report["errors"], len(replies) - 1)
        self.assertEqual(result.stderr.count(b"request "), 1)


# Simulate expired health, one disabled real and unequal initial weights.
FIXTURE = r'''
sleep() { :; }
seq() { if [[ $* == '1 50' ]]; then echo 1; else command seq "$@"; fi; }
python3() {
    local service=$3 weights selector enabled=true counts=10,5,3,1,1 elapsed=1
    if [[ $1 == */traffic.py ]]; then
        local phase=$(wc -l < bursts)
        echo "$2 $3 $4 $5" >> bursts
        if [[ $4 == 1 ]]; then counts=0,1,0,0,0; fi
        case "$phase:$FAULT" in
            2:drain) ;;
            2:short) ;;
            2:*|3:recovery) counts=0,10,6,2,2 ;;
            0:total) counts=0,0,0,0,0 ;;
            0:elapsed) elapsed=null ;;
        esac
        echo "{\"errors\":0,\"total\":$4,\"counts\":[$counts],\"elapsed\":$elapsed}"
        return
    fi
    case $2 in
        health) touch "$service.health" ;;
        enable) [[ -f l3b-demo.health && -f l3b-demo-v6-hash.health && -f l3b-demo-v6-wrr.health ]] || exit 2
                touch "$service.live" ;;
        disable) rm "$service.live" ;;
        weights) echo "$service ${*:4}" >> changes
                 if [[ $FAULT == initial && ! -f failed ]]; then touch failed; return 1; fi
                 echo "[${4#*=},${5#*=},${6#*=},${7#*=},${8#*=}]" > "$service" ;;
        snapshot)
            weights=$(cat "$service" 2>/dev/null || echo '[2,1,1,1,1]')
            selector=$weights
            if [[ ! -f $service.live ]]; then enabled=false; selector="[0,${weights#*,}"; fi
            if [[ $FAULT == reset && $service == l3b-demo-v6-hash && $(wc -l < bursts) == 4 ]]; then
                selector='[10,5,3,1,1]'
            fi
            echo "{\"enabled\":[$enabled,true,true,true,true],\"weights\":$weights,\"selector_weights\":$selector,\"counters\":{\"192.0.2.11\":$(wc -l < bursts)}}" ;;
    esac
}
touch bursts
source "$1"
'''


@unittest.skipUnless(shutil.which("jq"), "show.sh requires jq")
class Walkthrough(unittest.TestCase):
    def test_short_cycle_and_failure_cleanup(self):
        for fault in ("short", "cycle", "initial", "total", "elapsed", "drain", "recovery", "reset"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as directory:
                rounds = "1" if fault == "short" else "20"
                result = subprocess.run(
                    ["bash", "-c", FIXTURE, "bash", HERE / "show.sh"], cwd=directory,
                    env=dict(os.environ, ROUNDS=rounds, TRAFFIC_CONCURRENCY="3", FAULT=fault),
                    capture_output=True, text=True, timeout=15)
                root = Path(directory)
                changes = (root / "changes").read_text().splitlines()
                equal = " ".join(f"{ip}=1" for ip in demo.REALS)
                self.assertEqual(changes[-3:], [f"{name} {equal}" for name in demo.VIPS])
                for service in demo.VIPS:
                    self.assertTrue((root / f"{service}.live").exists(), result.stderr)
                    self.assertEqual((root / service).read_text().strip(), "[1,1,1,1,1]")
                if fault in ("short", "cycle"):
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("0.75" if fault == "short" else "80 fresh connections", result.stdout)
                    self.assertEqual((root / "bursts").read_text().splitlines(), [
                        f"{vip} 18080 {rounds} 3" for vip in ["198.51.100.10"] + ["2001:db8:10::11"] * 3])
                    self.assertLess(len(result.stdout.encode()), 8192)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertNotIn("Summary:", result.stdout)
                    if fault == "initial":
                        self.assertFalse((root / "bursts").read_text())
                        continue
                    self.assertIn({"total": "successful connections", "elapsed": "successful connections",
                                   "drain": "while disabled", "recovery": "did not answer",
                                   "reset": "on l3b-demo-v6-hash"}[fault],
                                  result.stderr)


if __name__ == "__main__":
    unittest.main()
