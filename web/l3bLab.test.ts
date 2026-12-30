import { execFile } from 'node:child_process';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { Readable } from 'node:stream';
import { expect, it, vi } from 'vitest';
import { l3bLab } from './l3bLab';

vi.mock('node:child_process', () => {
    const execFile = vi.fn();
    return { execFile, default: { execFile } };
});

it('rejects foreign, malformed and overlapping requests before running just', async () => {
    const use = vi.fn();
    const configure = l3bLab('l3b-live').configureServer;
    if (typeof configure !== 'function') throw Error('missing middleware');
    const logger = { error: vi.fn() };
    Reflect.apply(configure, {}, [{ middlewares: { use }, config: { logger } }]);
    const handle = use.mock.calls[0][1];
    const request = async (index: number, origin = 'http://localhost:3000', action = 'drain') => {
        const req = Readable.from([JSON.stringify({ scheduler: 'wrr', action, index, weight: 1 })]);
        const res = { writeHead: vi.fn().mockReturnThis(), end: vi.fn() };
        await handle(Object.assign(req, {
            method: 'POST', headers: { origin, host: 'localhost:3000', 'content-type': 'application/json' },
        }), res);
        return res;
    };
    expect((await request(1, 'http://elsewhere')).writeHead).toHaveBeenCalledWith(403);
    expect((await request(6)).writeHead).toHaveBeenCalledWith(400);
    expect(execFile).not.toHaveBeenCalled();
    await request(1);
    expect((await request(2)).writeHead).toHaveBeenCalledWith(409);
    expect(execFile).toHaveBeenCalledTimes(1);
    const finish = vi.mocked(execFile).mock.calls[0][3];
    if (typeof finish !== 'function') throw Error('missing callback');
    finish(new Error('failed'), '', 'lab-stage:mutation');
    const res = await request(2);
    expect(execFile).toHaveBeenCalledTimes(2);
    expect(execFile).toHaveBeenLastCalledWith('just', [
        'lab', '--session', 'l3b-live', 'exec', '--', 'python3', '-B',
        '/tmp/yanet/l3b-demo/web.py', 'wrr', 'drain', '2', '1',
    ], expect.any(Object), expect.any(Function));
    const success = vi.mocked(execFile).mock.calls[1][3];
    if (typeof success !== 'function') throw Error('missing callback');
    success(null, '{"revision":2}', '');
    expect(res.writeHead).toHaveBeenCalledWith(502);
    const batch = {
        revision: '2', vip: '2001:db8:10::11', validMs: 2000, total: 40, elapsed: 0.1, errors: 0,
        counts: [10, 0, 10, 10, 10],
        reals: Array.from({ length: 5 }, (_, i) => ({
            ip: '192.0.2.' + (11 + i), packets: '120', weight: 1, selector: i === 1 ? 0 : 1,
            admin: i !== 1, health: true, enabled: i !== 1, blocked: false,
        })),
    };
    for (const size of [4, 5]) {
        const response = await request(2);
        const reply = vi.mocked(execFile).mock.calls.at(-1)?.[3];
        if (typeof reply !== 'function') throw Error('missing callback');
        const text = JSON.stringify({ ...batch, reals: batch.reals.slice(0, size) });
        reply(null, text, '');
        if (size === 4) {
            expect(response.writeHead).toHaveBeenCalledWith(502);
        } else {
            expect(response.writeHead).toHaveBeenCalledWith(200, { 'Content-Type': 'application/json' });
            expect(response.end).toHaveBeenCalledWith(text);
        }
    }
    const { execFileSync } = await vi.importActual<typeof import('node:child_process')>('node:child_process');
    const guest = execFileSync('python3', ['-B', '-c', `
import tempfile
from pathlib import Path
from unittest.mock import patch
import web
from test_demo import disabled_sample
with tempfile.TemporaryDirectory() as tmp, patch.object(web, 'JOB', Path(tmp) / 'job'):
    args = ['wrr', 'drain', '2', '1']
    with patch('subprocess.run'):
        web.start_change(args)
    disabled_sample()
    with patch.object(web, 'exchange'):
        web.change(web.current_job()['id'], args)
    disabled_sample()
    web.save_job(dict(id=web.current_job()['id'], state='running', until=web.demo.now() + 95000))
    with patch.object(web, 'LEASE', Path(tmp) / 'lease'), patch.object(web.live, 'TERMINAL_FENCE', Path(tmp) / 'marker'):
        with patch.object(web.live, 'sample', return_value={}), patch.object(web.adapter, 'current', side_effect=web.adapter.RevisionMismatch('revision')):
            web.main(['wrr', 'sample', '1', '1'])
            web.save_job(dict(id=web.current_job()['id'], state='failed', stage='weights'))
            web.main(['wrr', 'sample', '1', '1'])
`], {
        cwd: resolve(dirname(fileURLToPath(import.meta.url)), '../lab/scenarios/l3b-five-reals'),
        encoding: 'utf8',
        timeout: 5000,
    });
    const [job, running, done, transition, failed] = guest.trim().split('\n');
    const launch = await request(2);
    const count = vi.mocked(execFile).mock.calls.length;
    const launchCall = vi.mocked(execFile).mock.calls.at(-1);
    expect(launchCall?.[2]).toMatchObject({ timeout: 5000 });
    const started = launchCall?.[3];
    if (typeof started !== 'function') throw Error('missing callback');
    const queued = request(1, undefined, 'sample');
    await new Promise<void>(resolve => setImmediate(resolve));
    expect((await request(2)).writeHead).toHaveBeenCalledWith(409);
    expect(execFile).toHaveBeenCalledTimes(count);
    started(null, job, '');
    expect(launch.writeHead).toHaveBeenCalledWith(202, { 'Content-Type': 'application/json' });
    expect(launch.end).toHaveBeenCalledWith(job);
    const first = await queued;
    expect(execFile).toHaveBeenCalledTimes(count + 1);
    for (const [state, sample] of [['running', running], ['done', done]]) {
        const response = state === 'running' ? first : await request(1, undefined, 'sample');
        const call = vi.mocked(execFile).mock.calls.at(-1);
        expect(call?.[1]).toContain('sample');
        const reply = call?.[3];
        if (typeof reply !== 'function') throw Error('missing callback');
        reply(null, sample, '');
        expect(response.writeHead).toHaveBeenCalledWith(200, { 'Content-Type': 'application/json' });
        expect(response.end).toHaveBeenCalledWith(sample);
        expect(JSON.parse(sample).job).toMatchObject({ id: JSON.parse(job).id, state });
    }
    const publishing = await request(1, undefined, 'sample');
    const pending = vi.mocked(execFile).mock.calls.at(-1)?.[3];
    if (typeof pending !== 'function') throw Error('missing callback');
    pending(null, transition, '');
    expect(JSON.parse(transition)).toMatchObject({ id: JSON.parse(job).id, state: 'running' });
    expect(publishing.writeHead).toHaveBeenCalledWith(202, { 'Content-Type': 'application/json' });
    const unavailable = await request(1, undefined, 'sample');
    const reply = vi.mocked(execFile).mock.calls.at(-1)?.[3];
    if (typeof reply !== 'function') throw Error('missing callback');
    reply(null, failed, '');
    expect(unavailable.writeHead).toHaveBeenCalledWith(502, {
        'X-Lab-Job': JSON.parse(job).id, 'X-Lab-Stage': 'weights',
    });
});
