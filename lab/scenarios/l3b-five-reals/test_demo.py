import asyncio
from concurrent.futures import ThreadPoolExecutor
import io
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import call, patch

import web
import adapter
import demo
import traffic


HERE = Path(__file__).resolve().parent
BODY = b"real-1 (127.0.0.1:18081)\n"
OK = b"HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n" % len(BODY) + BODY


# Exercise the guest serializer with five drained reals and a full timeout burst.
def disabled_sample():
    service = web.live.SERVICE
    rows = [dict(real=dict(key=dict(destination_address=adapter.encoded(ip))),
                 admin_enabled=False, health_eligible=True, effective_enabled=False,
                 deadline_ms=4000, checker_deadline_ms=3000, selector_weight=0) for ip in demo.REALS]
    groups = [{}] + [dict(values=[dict(metric='forwarded', packets=i)]) for i in range(5)]
    page = dict(reals=rows, groups=groups, vs_state={})
    data = dict(identity={}, revision='2', weights={service: [1] * 5})
    with patch.object(adapter, 'current', return_value=data), patch.object(adapter, 'verify'), \
            patch.object(demo, 'now', return_value=1000), \
            patch.object(adapter, 'display_status', return_value=page), patch.object(web.live, 'fence', return_value=False), \
            patch.object(traffic, 'send_one', side_effect=traffic.ConnectTimeout):
        web.run('wrr', 'sample', 1, 1)


class Operator(unittest.TestCase):
    def setUp(self):
        self.identity = dict(instance='default', epoch='boot')
        self.weights = {name: [1] * 5 for name in demo.ALL_VIPS}

    def test_change_keeps_read_only_bursts_running_until_confirmed(self):
        args = ['wrr', 'drain', '1', '1']
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'JOB', Path(tmp) / 'job'), \
                patch.object(web.live, '__file__', str(Path(tmp) / 'live.py')), \
                patch.object(web.live, 'TERMINAL_FENCE', Path(tmp) / 'marker'), \
                patch('sys.stdout', io.StringIO()) as output, patch('signal.alarm'), \
                patch('subprocess.run') as start, patch.object(web, 'exchange') as exchange:
            with open(web.live.__file__, 'w') as worker:
                web.main(args)
                job = json.loads(output.getvalue())
                self.assertEqual(job['state'], 'running')
                self.assertIn('--unit=l3b-live-change-' + job['id'], start.call_args.args[0])
                self.assertIn('--no-block', start.call_args.args[0])
                self.assertLessEqual(start.call_args.kwargs['timeout'], 1)
                self.assertEqual(start.call_args.args[0][-6:], ['change', job['id'], *args])
                web.fcntl.flock(worker, web.fcntl.LOCK_SH)
                with patch.object(web, 'run') as sample:
                    web.main(['wrr', 'sample', '1', '1'])
                    sample.assert_called_once_with('wrr', 'sample', 1, 1)
                with patch.object(web.live, 'sample', side_effect=TimeoutError), patch('sys.stderr', io.StringIO()) as err, \
                        self.assertRaises(TimeoutError):
                    web.main(['wrr', 'sample', '1', '1'])
                self.assertIn('lab-stage:traffic', err.getvalue())
                with self.assertRaisesRegex(SystemExit, 'lock'):
                    web.main(args)
                exchange.assert_not_called()
                web.main(['change', job['id'], *args])
                exchange.assert_called_once_with('wrr', 'drain', 1, 1, verify_only=True)
            self.assertEqual(web.current_job(), dict(id=job['id'], state='done'))
            with self.assertRaisesRegex(SystemExit, 'superseded'):
                web.change(job['id'], args)

    def test_publication_retries_metadata_without_replaying_the_burst(self):
        old = dict(identity=self.identity, revision='1', weights=self.weights)
        new = dict(old, revision='2')
        page = dict(reals=[dict(health_eligible=False, checker_deadline_ms=3000)] * 5, vs_state={},
                    groups=[{}] + [dict(values=[dict(metric='forwarded', packets=0)])] * 5)
        for reads, checks in (([adapter.RevisionMismatch(), new], [None]), ([old, new], [adapter.RevisionMismatch(), None])):
            with self.subTest(reads=reads), patch.object(web, 'current_job', return_value=dict(state='running')), \
                    patch.object(web.live, 'sample', return_value=dict(total=40)) as sample, \
                    patch.object(adapter, 'current', side_effect=reads), patch.object(adapter, 'verify', side_effect=checks), \
                    patch.object(adapter, 'display_status', return_value=page), patch.object(web.live, 'fence', return_value=False), \
                    patch.object(demo, 'address', side_effect=demo.REALS), patch.object(demo, 'now', return_value=1000), \
                    patch('sys.stdout', io.StringIO()) as out, patch('time.sleep'):
                web.run('wrr', 'sample', 1, 1)
                sample.assert_called_once_with(web.live.VIP, concurrency=40)
                self.assertEqual(json.loads(out.getvalue())['revision'], '2')

    def test_expired_worker_cannot_touch_terminal_or_lease(self):
        with patch.object(web, 'current_job', return_value=dict(id='old', state='running', until=1000)), \
                patch.object(demo, 'now', return_value=1000), patch('signal.alarm'), patch('sys.stderr', io.StringIO()), \
                patch.object(web.live, 'TERMINAL_FENCE'), patch.object(web.live, 'release_terminal') as release, \
                patch.object(web, 'exchange') as exchange, patch.object(web, 'save_job') as save:
            with self.assertRaisesRegex(SystemExit, 'expired'):
                web.main(['change', 'old', 'wrr', 'reset', '1', '1'])
            release.assert_not_called()
            exchange.assert_not_called()
            save.assert_not_called()

    def test_late_worker_only_has_remaining_job_budget(self):
        with patch.object(web, 'current_job', return_value=dict(id='one', state='running', until=1500)), \
                patch.object(demo, 'now', return_value=1000) as clock, patch('signal.setitimer') as timer, \
                patch.object(web, 'exchange', side_effect=lambda *a, **kw: setattr(clock, 'return_value', 1500)), \
                patch.object(web, 'save_job') as save:
            web.change('one', ['wrr', 'reset', '1', '1'])
            self.assertEqual(timer.call_args_list[0], call(web.signal.ITIMER_REAL, 0.5))
            save.assert_not_called()

    def test_concurrent_samples_extend_only_a_live_preexisting_lease(self):
        job = dict(state='running', leased=True)
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(web, 'current_job', return_value=job), patch.object(demo, 'now', return_value=1000) as clock:
            web.LEASE.write_text('1200')
            web.sustain(0)
            self.assertEqual(web.LEASE.read_text(), '1200')
            with open(adapter.__file__) as worker:
                web.fcntl.flock(worker, web.fcntl.LOCK_EX)
                web.sustain(2000)
                self.assertEqual(web.LEASE.read_text(), '1200')
            web.sustain(2000)
            self.assertEqual(web.LEASE.read_text(), '31000')
            clock.return_value = 30000
            job['leased'] = False
            web.sustain(32000)
            self.assertEqual(web.LEASE.read_text(), '31000')
            job['leased'] = True
            clock.return_value = 31000
            web.sustain(32000)
            self.assertEqual(web.LEASE.read_text(), '31000')
            with patch.object(web.live, 'fence', return_value=False):
                web.cleanup()
            self.assertFalse(web.LEASE.exists())

    def test_sample_during_fail_renews_only_the_original_lease(self):
        args = ['wrr', 'fail', '2', '1']
        data = dict(identity=self.identity, revision='1', weights=self.weights)
        page = dict(reals=[dict(health_eligible=False, checker_deadline_ms=3000)] * 5, vs_state={},
                    groups=[{}] + [dict(values=[dict(metric='forwarded', packets=0)])] * 5)

        def fence(action, listener, index):
            if action == '-C':
                return (listener, index) in blocked
            if action == '-I':
                blocked.add((listener, index))
            else:
                blocked.remove((listener, index))

        def pending(*args):
            self.assertEqual(web.LEASE.read_text(), '1200' if start == 1100 else '31400')
            clock.return_value = sample
            with patch.object(web, 'stage'):
                web.main(['wrr', 'sample', '1', '1'])
            self.assertEqual(web.LEASE.read_text(), str(expiry))
            raise TimeoutError('confirmation')

        for start, sample, expiry, remaining in ((1100, 1100, 31100, [1, 2]), (1400, 1800, 31400, [2])):
            blocked = {(web.live.LISTENER, 1)}
            with self.subTest(start=start), tempfile.TemporaryDirectory() as tmp, \
                    patch.object(web, 'JOB', Path(tmp) / 'job'), patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                    patch.object(web.live, 'TERMINAL_FENCE', Path(tmp) / 'marker'), patch('subprocess.run'), \
                    patch('signal.alarm'), patch('signal.setitimer'), \
                    patch('sys.stdout', io.StringIO()), patch('sys.stderr', io.StringIO()), \
                    patch.object(demo, 'now', return_value=1100) as clock, patch.object(demo, 'address', side_effect=demo.REALS), \
                    patch.object(adapter, 'current', return_value=data), patch.object(adapter, 'verify'), \
                    patch.object(adapter, 'display_status', return_value=page), patch.object(web.live, 'sample', return_value={}), \
                    patch.object(web.live, 'fence', side_effect=fence), patch.object(web.live, 'observed', side_effect=pending):
                web.LEASE.write_text('1200')
                web.main(args)
                job = web.current_job()
                self.assertTrue(job['leased'])
                clock.return_value = start
                with self.assertRaisesRegex(TimeoutError, 'confirmation'):
                    web.main(['change', job['id'], *args])
                clock.return_value = max(1200, sample)
                web.cleanup()
                self.assertEqual(blocked, {(web.live.LISTENER, i) for i in remaining})
                clock.return_value = expiry
                web.cleanup()
                self.assertFalse(blocked)
                self.assertFalse(web.LEASE.exists())

    def test_previous_failure_does_not_hide_unrelated_sampling_errors(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(web, 'current_job', return_value=dict(id='old', state='failed', stage='weights')), \
                patch.object(web.live, 'sample', side_effect=TimeoutError), patch('signal.alarm'), \
                patch('sys.stderr', io.StringIO()) as err, patch('sys.stdout', io.StringIO()) as out:
            with self.assertRaises(TimeoutError):
                web.main(['wrr', 'sample', '1', '1'])
            self.assertIn('lab-stage:traffic', err.getvalue())
            self.assertEqual(out.getvalue(), '')

    def test_successful_read_retires_a_previously_failed_change(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'JOB', Path(tmp) / 'job'), \
                patch.object(web, 'exchange') as exchange, patch('signal.alarm'):
            web.save_job(dict(id='old', state='failed', stage='weights'))
            web.main(['wrr', 'sample', '1', '1'])
            exchange.assert_called_once_with('wrr', 'sample', 1, 1)
            self.assertIsNone(web.current_job())

    def test_worker_verifies_health_without_sending_traffic(self):
        for health in (True, None):
            with self.subTest(health=health), tempfile.TemporaryDirectory() as tmp, \
                    patch.object(web, 'JOB', Path(tmp) / 'job'), patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                    patch.object(demo, 'now', return_value=1000), patch.object(adapter, 'current'), \
                    patch.object(adapter, 'state') as state, patch.object(web.live, 'sample') as burst, \
                    patch.object(adapter, 'display_status', return_value=dict(reals=[
                        dict(health_eligible=health, deadline_ms=4000, checker_deadline_ms=3000) for _ in demo.REALS])):
                web.save_job(dict(id='one', state='running', until=95000))
                web.LEASE.write_text('10000')
                web.change('one', ['wrr', 'drain', '1', '1'])
                state.assert_called_once_with(web.live.SERVICE, demo.REALS[0], False)
                burst.assert_not_called()
                self.assertEqual(web.LEASE.read_text(), '31000' if health else '10000')
                self.assertEqual(web.current_job()['state'], 'done')

    def test_readback_failure_is_distinct_from_rejected_mutation(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'JOB', Path(tmp) / 'job'), \
                patch.object(web, 'LEASE', Path(tmp) / 'lease'), patch.object(adapter, 'state') as state, \
                patch.object(adapter, 'current', side_effect=[{}, RuntimeError('revision')]):
            web.save_job(dict(id='one', state='running', until=demo.now() + 95000))
            with self.assertRaisesRegex(RuntimeError, 'revision'):
                web.change('one', ['wrr', 'drain', '1', '1'])
            state.assert_called_once()
            self.assertEqual(web.current_job(), dict(id='one', state='failed', stage='verification'))

    def test_killed_worker_cannot_leave_a_permanent_pending_change(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'JOB', Path(tmp) / 'job'), \
                patch.object(demo, 'now', return_value=95000):
            web.save_job(dict(id='old', state='running', until=95000))
            self.assertEqual(web.current_job()['state'], 'failed')
            with self.assertRaisesRegex(SystemExit, 'superseded'):
                web.change('old', ['wrr', 'reset', '1', '1'])

    def test_absent_checker_masks_unexpired_health(self):
        page = dict(reals=[dict(deadline_ms=1100, health_eligible=True, effective_enabled=True)])
        with patch.object(adapter, 'status', return_value=page), patch('subprocess.run') as check, \
                patch.object(demo, 'now', return_value=1000):
            check.return_value.returncode = 3
            row, = adapter.display_status('l3b-demo')['reals']
            self.assertEqual(adapter.valid_ms([row]), 100)
        self.assertIsNone(row['health_eligible'])
        self.assertTrue(row['effective_enabled'])

    def test_expiry_during_checker_snapshot_invalidates_admission(self):
        real = dict(incarnation='a')
        page = dict(vs={}, reals=[dict(real=real, deadline_ms='100', selector_weight=10, health_eligible=True, effective_enabled=True)])
        states = dict(end=dict(complete=True), states=[dict(real=real, assignment_id='YQ==')])
        with patch.object(adapter, 'status', return_value=page), patch('subprocess.run') as check, \
                patch.object(demo, 'rpc', return_value=states), patch.object(demo, 'now', return_value=100), \
                patch.object(adapter, 'checker_snapshot', return_value={'a': (True, 200, 1)}):
            check.return_value.returncode = 0
            row, = adapter.display_status('l3b-demo')['reals']
        self.assertIsNone(row['health_eligible'])
        self.assertIsNone(row['effective_enabled'])
        self.assertIsNone(row['selector_weight'])

    def test_display_expires_at_earliest_evidence(self):
        for health in (True, False):
            real = dict(incarnation='a')
            row = dict(real=real, deadline_ms='1200', health_eligible=health, effective_enabled=health)
            states = dict(end=dict(complete=True), states=[dict(real=real, assignment_id='YQ==')])
            with patch.object(adapter, 'status', return_value=dict(vs={}, reals=[row])), \
                    patch('subprocess.run') as check, patch.object(demo, 'rpc', return_value=states), \
                    patch.object(adapter, 'checker_snapshot', return_value={'a': (health, 1050, 1)}), \
                    patch.object(demo, 'now', return_value=1000):
                check.return_value.returncode = 0
                rows = adapter.display_status('l3b-demo')['reals']
                self.assertIs(rows[0]['health_eligible'], health)
                self.assertEqual(adapter.valid_ms(rows), 50)
                if health:
                    row['deadline_ms'] = '1010'
                    self.assertEqual(adapter.valid_ms(rows), 10)

    def test_all_disabled_sample_runs_one_wave(self):
        with patch.object(traffic, 'measure', wraps=traffic.measure) as measure, patch('sys.stdout', io.StringIO()) as out:
            disabled_sample()
        self.assertEqual(measure.call_args.args[2:], (40, 40, 1))
        reply = json.loads(out.getvalue())
        self.assertEqual((reply['total'], reply['errors'], reply['timeouts']), (40, 40, 40))
        self.assertEqual(reply['validMs'], 2000)
        self.assertEqual(reply['connect_timeouts'], 40)

    def test_terminal_disconnect_restores_drained_real_and_custom_weights(self):
        live = web.live
        original = [9, 8, 3, 2, 1]
        deadline = demo.now() + 3000
        row = dict(admin_enabled=False, health_eligible=True, deadline_ms=deadline, checker_deadline_ms=deadline)
        with patch.object(live, 'rows', return_value=[row]), \
                patch.object(adapter, 'current', return_value=dict(weights={live.SERVICE: original})), \
                patch('os.path.exists', return_value=False), patch.object(live, 'observed'), \
                patch.object(live, 'fence', return_value=False), \
                patch.object(live, 'release_terminal') as release, patch.object(adapter, 'state') as state, \
                patch.object(live, 'set_weights') as weights, patch.object(live, 'expire_display', side_effect=OSError), \
                patch.object(live, 'sample', side_effect=EOFError), self.assertRaises(EOFError):
            live.run()
        self.assertEqual(release.call_count, 2)
        self.assertEqual([c.args[-1] for c in state.call_args_list], [True, False])
        self.assertEqual(weights.call_args_list, [call(live.EQUAL), call(original)])

    def test_terminal_without_checks_cannot_start_a_reset(self):
        live = web.live
        with patch.object(live, 'rows', return_value=[dict(health_eligible=None)] * 5), \
                patch.object(adapter, 'current', return_value=dict(weights=self.weights)), \
                patch('os.path.exists', return_value=False), patch.object(live, 'fence', return_value=False), \
                patch.object(adapter, 'state') as state, patch.object(live, 'set_weights') as weights:
            with self.assertRaisesRegex(SystemExit, 'STALE'):
                live.run()
            state.assert_not_called()
            weights.assert_not_called()

    def test_terminal_quit_after_isolate_waits_for_original_weight_only_if_previously_healthy(self):
        live = web.live
        for healthy in (True, False):
            events = []
            row = dict(admin_enabled=True, health_eligible=healthy, deadline_ms=3000, checker_deadline_ms=3000)
            with self.subTest(healthy=healthy), patch.object(live, 'rows', return_value=[row] * 5), \
                    patch.object(demo, 'now', return_value=1000), patch('signal.setitimer'), \
                    patch.object(adapter, 'current', return_value=dict(weights={live.SERVICE: live.WEIGHTED})), \
                    patch('os.path.exists', return_value=False), patch.object(live, 'fence', return_value=False), \
                    patch.object(live, 'release_terminal', side_effect=lambda: events.append('release')), \
                    patch.object(live, 'isolate', side_effect=lambda: events.append('isolate')), \
                    patch.object(adapter, 'state', side_effect=lambda *args: events.append('admin')), \
                    patch.object(live, 'set_weights', side_effect=events.append), \
                    patch.object(live, 'observed', side_effect=lambda *args: events.append(args)), \
                    patch.object(live, 'sample', return_value=dict(counts=[8] * 5, errors=0)), \
                    patch.multiple(live, draw=lambda *args: None, expire_display=lambda: None), patch('sys.stdin'), \
                    patch('select.select', return_value=([1], [], [])), patch('os.read', side_effect=[b'4', b'q']):
                live.run()
            expected = ['isolate', 'release', 'admin', live.WEIGHTED]
            if healthy:
                expected.append((live.SERVICE, 1, True))
            self.assertEqual(events[events.index('isolate'):], expected)

    def test_isolation_waits_for_down_before_enabling_admin(self):
        live = web.live
        events = []
        with tempfile.TemporaryDirectory() as tmp, patch.object(live, 'TERMINAL_FENCE', Path(tmp) / 'marker'), \
                patch.object(live, 'fence', return_value=False) as fence, \
                patch.object(live, 'observed', side_effect=lambda *args: events.append(args)), \
                patch.object(adapter, 'state', side_effect=lambda *args: events.append(args)):
            live.release_terminal()
            fence.assert_not_called()
            live.isolate()
            self.assertEqual(events, [(live.SERVICE, 1, False), (live.SERVICE, demo.REALS[0], True)])
            self.assertTrue(live.TERMINAL_FENCE.exists())

            def remove(action):
                if action == '-D':
                    events.append('remove')
                return True

            fence.side_effect = remove
            live.drain()
            self.assertEqual(events[2:], [(live.SERVICE, demo.REALS[0], False), 'remove', (live.SERVICE, 1, True)])
            self.assertFalse(live.TERMINAL_FENCE.exists())

    def test_weight_changes_require_checker_and_open_dataplane(self):
        data = dict(identity=self.identity, revision='1', weights=self.weights)
        with patch.object(adapter, 'current', return_value=data), patch.object(adapter, 'apply'), \
                patch.object(adapter, 'wait') as wait:
            adapter.weights(web.live.SERVICE, web.live.WEIGHTED)
        confirmed = wait.call_args.args[1]
        rows = [dict(health_eligible=True, configured_weight=w, checker_weight=w) for w in web.live.WEIGHTED]
        rows[0].update(configured_weight=1)
        self.assertFalse(confirmed(rows))
        rows[0].update(health_eligible=False)
        self.assertTrue(confirmed(rows))
        rows[0].update(checker_weight=1)
        self.assertFalse(confirmed(rows))

    def test_failed_poll_does_not_extend_fence(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(web, 'run', side_effect=RuntimeError('revision')), patch.object(web.live, 'fence', return_value=True):
            stamp = str(demo.now() + 20000)
            web.LEASE.write_text(stamp)
            for action in ('sample', 'fail'):
                with self.assertRaisesRegex(RuntimeError, 'revision'):
                    web.exchange('wrr', action, 1, 1)
                self.assertEqual(web.LEASE.read_text(), stamp)
            with patch.object(web, 'run', return_value=0):
                web.exchange('wrr', 'sample', 1, 1)
            self.assertEqual(web.LEASE.read_text(), stamp)

    def test_revision_error_before_first_fail_leaves_no_lease(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(adapter, 'current', side_effect=RuntimeError('revision')):
            with self.assertRaisesRegex(RuntimeError, 'revision'):
                web.exchange('wrr', 'fail', 1, 1)
            self.assertFalse(web.LEASE.exists())

    def test_expired_lease_is_cleaned_even_with_fresh_evidence(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(demo, 'now', return_value=1000) as clock:
            web.renew()

            def scan(action, listener, index):
                clock.return_value = 31000
                return (listener, index) == (web.live.LISTENER, 1)

            with patch.object(web, 'run', return_value=34000), patch.object(web.live, 'fence', side_effect=scan) as fence:
                with self.assertRaisesRegex(RuntimeError, 'lease expired'):
                    web.exchange('wrr', 'restore', 2, 1)
                fence.assert_any_call('-D', web.live.LISTENER, 1)
            self.assertFalse(web.LEASE.exists())

    def test_failed_first_isolation_is_cleaned_up(self):
        blocked = set()

        def fence(action, listener, index):
            key = (listener, index)
            if action == '-C':
                return key in blocked
            if action == '-I':
                self.assertTrue(web.LEASE.exists())
                blocked.add(key)
            else:
                self.assertEqual(action, '-D')
                blocked.remove(key)

        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(demo, 'now', return_value=1000) as clock, patch.object(adapter, 'current'), \
                patch.object(web.live, 'fence', side_effect=fence), patch.object(web.live, 'observed', side_effect=TimeoutError):
            with self.assertRaises(TimeoutError):
                web.exchange('wrr', 'fail', 1, 1)
            self.assertEqual(blocked, {(web.live.LISTENER, 1)})
            clock.return_value = 31000
            web.cleanup()
            self.assertFalse(blocked)
            self.assertFalse(web.LEASE.exists())

    def test_filter_scan_cannot_renew_expired_evidence(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(demo, 'now', return_value=1000) as clock, patch.object(web, 'run', return_value=1100):
            web.renew()

            def scan(*args):
                clock.return_value = 1100
                return True

            with patch.object(web.live, 'fence', side_effect=scan):
                web.exchange('wlc', 'restore', 1, 1)
            self.assertEqual(web.LEASE.read_text(), '31000')

    def test_weight_changes_only_selected_real_on_selected_vip(self):
        service = 'l3b-demo-v6-wlc'
        self.weights[service] = [9, 8, 7, 6, 5]
        with patch.object(adapter, 'current', return_value=dict(weights=self.weights)), \
                patch.object(adapter, 'weights') as apply, patch.object(web.live, 'sample', side_effect=EOFError), \
                self.assertRaises(EOFError):
            web.run('wlc', 'weight', 3, 17)
        apply.assert_called_once_with(service, [9, 8, 17, 6, 5])
        self.assertTrue(all(values == [1] * 5 for name, values in self.weights.items() if name != service))

    def test_partial_pool_never_reaches_operator(self):
        self.weights['l3b-demo'].pop()
        with patch.object(adapter, 'operator') as rpc, self.assertRaises(ValueError):
            adapter.apply(self.identity, '2', self.weights)
        rpc.assert_not_called()

    def test_transport_success_does_not_confirm_revision(self):
        for result in (3, 2, 1):
            with self.subTest(result=result), patch.object(adapter, 'operator', side_effect=[
                dict(accepted_revision=2, apply_status=result),
                dict(**self.identity, accepted_revision=2, applied_revision=1 if result == adapter.APPLY_OK else 2),
            ]), patch.object(adapter, 'CURRENT') as path, self.assertRaises(RuntimeError):
                adapter.apply(self.identity, '2', self.weights)
            path.with_suffix.assert_not_called()

    def test_numeric_wire_revision_preserves_web_counter(self):
        revision = '9007199254740993'
        reply = dict(apply_status=1, accepted_revision=int(revision))
        status = dict(self.identity, accepted_revision=int(revision), applied_revision=int(revision))
        with tempfile.TemporaryDirectory() as tmp, patch.object(adapter, 'CURRENT', Path(tmp) / 'applied.json'), \
                patch('subprocess.check_output', side_effect=[json.dumps(reply), json.dumps(status)]) as rpc:
            adapter.apply(self.identity, revision, self.weights)
            request, readback = rpc.call_args_list
            self.assertEqual(request.args[0], [adapter.CLIENT, 'ApplyConfig', '127.0.0.1:8099'])
            self.assertEqual(json.loads(request.kwargs['input']),
                             dict(self.identity, revision=int(revision), snapshot=adapter.snapshot(self.weights)))
            self.assertEqual(readback.args[0], [adapter.CLIENT, 'GetStatus', '127.0.0.1:8099'])
            self.assertEqual(json.loads(adapter.CURRENT.read_text())['revision'], revision)

    def test_epoch_and_confirmed_revision(self):
        reply = dict(accepted_revision=2, apply_status=adapter.APPLY_OK)
        status = dict(**self.identity, accepted_revision=2, applied_revision=2)
        with tempfile.TemporaryDirectory() as tmp, patch.object(adapter, 'CURRENT', Path(tmp) / 'applied.json'):
            with patch.object(adapter, 'operator', side_effect=[reply, dict(status, epoch='other')]), self.assertRaises(RuntimeError):
                adapter.apply(self.identity, '2', self.weights)
            self.assertFalse(adapter.CURRENT.exists())
            with patch.object(adapter, 'operator', side_effect=[reply, status]):
                adapter.apply(self.identity, '2', self.weights)
            self.assertEqual(json.loads(adapter.CURRENT.read_text()),
                             dict(identity=self.identity, revision='2', weights=self.weights))

    def test_checker_requires_complete_unexpired_evidence(self):
        state = dict(id='a', health=2, weight=1, completed_cycles=1, completed_at_ms=1000, cycle_budget_ms=1500)
        batch = dict(snapshot_begin=True, snapshot_end=True, epoch='boot', states=[state])
        with patch('subprocess.check_output') as rpc, patch.object(demo, 'now', return_value=6500):
            rpc.return_value = json.dumps(batch)
            self.assertEqual(adapter.checker_snapshot(None), {})
            state['completed_at_ms'] += 1
            rpc.return_value = json.dumps(batch)
            self.assertEqual(adapter.checker_snapshot(None), {'a': (False, 6501, 1)})
            for health, success in ((adapter.UP, 0), (adapter.UP, 1000), (adapter.DOWN, 1002)):
                rpc.return_value = json.dumps(dict(batch, states=[dict(state, health=health, last_success_at_ms=success)]))
                self.assertEqual(adapter.checker_snapshot(None), {})
            for change in (dict(snapshot_begin=False), dict(snapshot_end=False), dict(epoch='')):
                rpc.return_value = json.dumps(dict(batch, **change))
                self.assertEqual(adapter.checker_snapshot(None), {})
            rpc.side_effect = subprocess.CalledProcessError(1, 'WatchHealth')
            self.assertEqual(adapter.checker_snapshot(None), {})

    def test_restart_requires_completed_probe_per_assignment(self):
        rows = [dict(real=dict(incarnation=i), deadline_ms=demo.now() + 10000,
                     health_eligible=True, effective_enabled=True) for i in 'abc']
        states = [dict(real=row['real'], assignment_id=adapter.base64.b64encode(row['real']['incarnation'].encode()).decode())
                  for row in rows]
        state = dict(health=1, weight=1, completed_cycles=1, completed_at_ms=demo.now(), cycle_budget_ms=1500)
        state['last_success_at_ms'] = state['completed_at_ms']
        batch = dict(snapshot_begin=True, snapshot_end=True, epoch='new', states=[
            dict(state, id='a'), dict(state, id='b', completed_cycles=0), dict(state, id='old')])
        with patch.object(adapter, 'status', return_value=dict(vs={}, reals=rows)), patch('subprocess.run') as check, \
                patch.object(demo, 'rpc', return_value=dict(end=dict(complete=True), states=states)), \
                patch('subprocess.check_output', return_value=json.dumps(batch)) as rpc:
            check.return_value.returncode = 0
            adapter.display_status('l3b-demo')
        rpc.assert_called_once_with([adapter.CLIENT, 'WatchHealth', '169.254.90.2:8098'], stderr=subprocess.PIPE, timeout=2)
        self.assertEqual([r['health_eligible'] for r in rows], [True, None, None])
        self.assertTrue(all(r['effective_enabled'] for r in rows))

    def test_only_adopted_fixture_permits_traffic(self):
        policy = dict(name='l3b-demo', policy_ref=dict(source='slb', key='web'), kind=2,
                      revision='337b69aed89c97c12f85f75c6f42d3706ba34d59077892d6fa951fb943994d79',
                      policy_token='token', policy_publication='publication', policy_digest='digest')
        reply = dict(adoption=1, cohort='workers', target_publication='target', services=[policy])
        self.assertTrue(adapter.adopted(reply))
        for change in (dict(services=[]), dict(adoption=2), dict(cohort=''), dict(target_publication='')):
            with self.subTest(change=change):
                self.assertFalse(adapter.adopted(dict(reply, **change)))
        for change in (dict(policy_ref=dict(source='slb', key='other')), dict(kind=4, revision='missing:1'),
                       dict(kind=3), dict(revision='1'), dict(policy_token=''), dict(policy_publication=''),
                       dict(policy_digest='')):
            with self.subTest(change=change):
                self.assertFalse(adapter.adopted(dict(reply, services=[dict(policy, **change)])))

    def test_pending_workers_report_actual_policy_and_stop_before_health(self):
        pending = dict(adoption=2, services=[dict(revision='pending-revision')])
        with patch.object(adapter, 'operator', return_value=dict(self.identity, accepted_revision=None, applied_revision=None)), \
                patch.object(adapter, 'submit_policy'), \
                patch.object(adapter, 'apply'), patch.object(demo, 'service_policies', return_value=pending), \
                patch('time.monotonic', side_effect=[0, 0, 20]), patch.object(adapter, 'wait') as health:
            with self.assertRaisesRegex(TimeoutError, 'pending-revision'):
                adapter.start()
            health.assert_not_called()

    def test_weight_change_preserves_other_pools_and_probe_endpoints(self):
        initial = adapter.snapshot(self.weights)
        self.assertEqual(initial['policies'], [dict(service_name='l3b-demo', ref=dict(source='slb', key='web'))])
        before = initial['virtual_services']
        self.weights['l3b-demo-v6-wrr'] = [10, 5, 3, 1, 1]
        updated = adapter.snapshot(self.weights)
        self.assertEqual(updated['policies'], initial['policies'])
        after = updated['virtual_services']
        self.assertEqual({service['service_name'] for service in after}, {'l3b-demo'})
        self.assertEqual([s['scheduler'] for s in after], [2, 2, 1, 3])
        self.assertEqual(len(after), 4)
        for previous, service in zip(before, after, strict=True):
            if service['scheduler'] != 1:
                self.assertEqual(previous, service)
            else:
                members = service['reals']['members']
                self.assertEqual([m['weight'] for m in members], [10, 5, 3, 1, 1])
                self.assertEqual([(m['probe']['endpoint_ip'], m['probe']['endpoint_port']) for m in members],
                                 [('2001:db8:20::2', port) for port in range(18081, 18086)])

    def test_restore_one_probe_leaves_other_failures_alone(self):
        with patch.object(web.live, 'fence', return_value=True) as fence, patch.object(web.live, 'observed'):
            web.probe('l3b-demo-v6-wrr', '[2001:db8:20::2]', 3, False)
        self.assertEqual([c.args for c in fence.call_args_list],
                         [('-C', '[2001:db8:20::2]', 3), ('-D', '[2001:db8:20::2]', 3)])


    def test_lease_follows_remaining_fences_across_vips(self):
        blocked = {(demo.ALL_VIPS['l3b-demo-v6-' + mode][2], 1) for mode in ('wrr', 'wlc')}

        def fence(action, listener, index):
            if action == '-C':
                return (listener, index) in blocked
            self.assertEqual(action, '-D')
            blocked.remove((listener, index))

        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(web.live, 'fence', side_effect=fence):
            web.renew()
            web.cleanup()
            self.assertEqual(len(blocked), 2)
            def slow(service, index, healthy):
                self.assertEqual((index, healthy), (1, True))
                self.assertNotIn((demo.ALL_VIPS[service][2], index), blocked)
                web.LEASE.write_text(str(demo.now() + 10000))

            page = dict(reals=[dict(health_eligible=True) for _ in demo.REALS],
                        groups=[{}] + [dict(values=[dict(metric='forwarded', packets=0)]) for _ in demo.REALS],
                        vs_state={})
            with patch.object(web.live, 'observed', side_effect=slow), patch.object(web.live, 'sample', return_value={}), \
                    patch.object(adapter, 'current', return_value=dict(weights=self.weights, revision='1')), \
                    patch.object(adapter, 'display_status', return_value=page), patch.object(adapter, 'valid_ms', return_value=3000), \
                    patch.object(demo, 'address', side_effect=demo.REALS * 2), patch('sys.stdout', io.StringIO()) as output:
                web.exchange('wrr', 'restore', 1, 1)
                web.cleanup()
                self.assertEqual(len(blocked), 1)
                self.assertEqual(blocked, {('[2001:db8:20::3]', 1)})
                web.exchange('wlc', 'restore', 1, 1)
                self.assertFalse(blocked)
                self.assertFalse(web.LEASE.exists())
                self.assertEqual([json.loads(line)['vip'] for line in output.getvalue().splitlines()],
                                 ['2001:db8:10::11', '2001:db8:10::12'])
            blocked.add((demo.ALL_VIPS['l3b-demo-v6-hash'][2], 3))
            web.LEASE.write_text('0')
            with patch.object(web, 'run', side_effect=lambda *args, **kwargs: self.assertFalse(blocked)):
                web.exchange('hash', 'sample', 1, 1)
            self.assertFalse(blocked)
            self.assertFalse(web.LEASE.exists())

            blocked.update((demo.ALL_VIPS['l3b-demo-v6-' + mode][2], 1) for mode in ('wrr', 'wlc'))
            with patch.object(demo, 'now', return_value=1100), patch.object(adapter, 'current'), \
                    patch.object(web.live, 'observed', side_effect=TimeoutError('confirmation')):
                web.LEASE.write_text('1200')
                with self.assertRaisesRegex(TimeoutError, 'confirmation'):
                    web.exchange('wrr', 'restore', 1, 1)
                self.assertEqual(blocked, {(demo.ALL_VIPS['l3b-demo-v6-wlc'][2], 1)})
                self.assertEqual(web.LEASE.read_text(), '1200')
                with self.assertRaisesRegex(TimeoutError, 'confirmation'):
                    web.exchange('wlc', 'restore', 1, 1)
                self.assertFalse(blocked)
                self.assertFalse(web.LEASE.exists())
                with patch.object(web, 'run', return_value=2000):
                    web.exchange('wlc', 'sample', 1, 1)
                self.assertFalse(web.LEASE.exists())

    def test_expired_cleanup_continues_after_inspection_error(self):
        def inspect(action, listener, index):
            if index == 1:
                raise subprocess.CalledProcessError(2, 'ip6tables')
            return index == 5

        with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'LEASE', Path(tmp) / 'lease'), \
                patch.object(web.live, 'fence', side_effect=inspect) as fence:
            web.LEASE.write_text('0')
            with self.assertRaisesRegex(RuntimeError, 'cleanup incomplete'):
                web.cleanup()
            fence.assert_any_call('-D', web.live.LISTENER, 5)
            self.assertTrue(web.LEASE.exists())

    def test_late_status_cannot_certify_convergence(self):
        with patch.object(adapter, 'status', return_value={'reals': []}), \
                patch.object(time, 'monotonic', side_effect=[0, 16]):
            with self.assertRaises(TimeoutError):
                adapter.wait('late', lambda rows: True)

    def test_reset_attempts_remaining_reals_after_failure(self):
        with patch.object(web.live, 'fence', return_value=False), \
                patch.object(demo, 'state', side_effect=[SystemExit(1), None, None, None, None]) as state, \
                patch.object(adapter, 'weights') as weights, \
                self.assertRaisesRegex(RuntimeError, 'partial reset: admin 1'):
            web.reset(web.live.SERVICE, web.live.LISTENER)
        self.assertEqual([call.args[1] for call in state.call_args_list], demo.REALS)
        weights.assert_called_once_with(web.live.SERVICE, web.live.EQUAL)


class Traffic(unittest.TestCase):
    def test_invalid_workload(self):
        for args in ("0 1 1", "1 0 1", "1 -1 1", "1 1 0", "1 1 nan", "1 1 inf"):
            with self.subTest(args=args):
                result = subprocess.run(
                    [sys.executable, "-B", HERE / "traffic.py", "127.0.0.1", "1", *args.split()],
                    capture_output=True, timeout=2)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(result.stdout)

    def test_only_connect_timeout_proves_admission_closed(self):
        async def stalled(*args):
            await asyncio.sleep(10)

        async def run():
            loop = asyncio.get_running_loop()
            with patch.object(loop, 'sock_connect', side_effect=stalled):
                dropped = await traffic.measure('127.0.0.1', 1, 1, 1, 0.02)
            with patch.object(loop, 'sock_connect', return_value=None), patch.object(traffic, 'http_request', side_effect=stalled):
                accepted = await traffic.measure('127.0.0.1', 1, 1, 1, 0.02)
            return dropped, accepted

        with patch('sys.stderr', io.StringIO()):
            dropped, accepted = asyncio.run(run())
        self.assertEqual((dropped['timeouts'], dropped['connect_timeouts']), (1, 1))
        self.assertEqual((accepted['timeouts'], accepted['connect_timeouts']), (1, 0))

    def test_socket_exhaustion_cannot_confirm_closed_admission(self):
        with patch.object(traffic, 'send_one', side_effect=OSError('no descriptors')), self.assertRaises(OSError):
            web.live.sample()

    def test_known_vip_requires_matching_listener(self):
        expanded = ("2001:0db8:0010:0000:0000:0000:0000:0011", "wrr", "[2001:db8:20::2]")
        for vip, _, listener in (*demo.ALL_VIPS.values(), expanded):
            good = f"real-1 ({listener}:18081)\n".encode()
            other = BODY if good != BODY else b"real-1 ([2001:db8:20::2]:18081)\n"
            with patch.object(traffic, "send_one", side_effect=[good, other]), \
                    patch("sys.stderr", io.StringIO()):
                batch = asyncio.run(traffic.measure(vip, 18080, 2, 1, 1))
            self.assertEqual(batch["errors"], 1)
            self.assertEqual(batch["invalid_http"], 1)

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


class Walkthrough(unittest.TestCase):
    def test_recovery_port_skips_session_on_second_page(self):
        vs = {"name": "l3b-demo"}
        pages = [
            {"page": {"vs": vs, "next_cursor": "YQ=="}},
            {"page": {"vs": vs, "records": [{"key": {"client_port": 9085}}], "complete": True}},
        ]
        with patch.object(demo, "rpc", side_effect=pages) as rpc, patch.object(socket, "socket"):
            self.assertEqual(demo.recovery_port("l3b-demo"), 9086)
        rpc.assert_called_with("ListSessions", name="l3b-demo", cursor="YQ==")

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
