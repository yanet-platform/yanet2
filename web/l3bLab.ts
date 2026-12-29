import { execFile } from 'node:child_process';
import type { Plugin } from 'vite';

const counter = (value: unknown) => typeof value === 'string' && /^\d+$/.test(value);
const natural = (value: number) => Number.isSafeInteger(value) && value >= 0;
const flag = (value: unknown) => value === null || typeof value === 'boolean';

const validBatch = (text: string, scheduler: string) => {
    const batch = JSON.parse(text);
    const suffix = scheduler === 'hash' ? '10' : scheduler === 'wrr' ? '11' : '12';
    return batch.vip === '2001:db8:10::' + suffix && counter(batch.revision)
        && natural(batch.validMs) && batch.validMs <= 3000
        && Number.isFinite(batch.elapsed) && batch.elapsed >= 0
        && natural(batch.errors) && batch.total === 40
        && Array.isArray(batch.counts) && batch.counts.length === 5 && batch.counts.every(natural)
        && batch.counts.reduce((sum: number, count: number) => sum + count, batch.errors) === batch.total
        && (batch.freshness == null || (natural(batch.freshness) && batch.freshness <= 3))
        && Array.isArray(batch.reals) && batch.reals.length === 5
        && batch.reals.every((real: Record<string, unknown>, i: number) =>
            real.ip === '192.0.2.' + (11 + i) && counter(real.packets)
            && typeof real.admin === 'boolean' && typeof real.blocked === 'boolean'
            && flag(real.health) && flag(real.enabled)
            && typeof real.weight === 'number' && natural(real.weight) && real.weight >= 1 && real.weight <= 100
            && (real.selector === null || (typeof real.selector === 'number' && natural(real.selector))));
};

export const l3bLab = (session: string): Plugin => ({
    name: 'l3b-lab',
    apply: 'serve',
    configureServer(server) {
        let busy = false;
        server.middlewares.use('/api/l3b-lab/Exchange', async (req, res) => {
            const host = req.headers.host ?? '';
            if (req.method !== 'POST' || !/^(localhost|127\.0\.0\.1)(:\d+)?$/.test(host)
                || req.headers.origin !== `http://${host}` || req.headers['content-type'] !== 'application/json') {
                res.writeHead(403).end();
                return;
            }
            try {
                let body = '';
                for await (const chunk of req) {
                    body += chunk;
                    if (body.length > 256) throw Error();
                }
                const { scheduler, action, index, weight } = JSON.parse(body);
                if (!['hash', 'wrr', 'wlc'].includes(scheduler)
                    || !['sample', 'reset', 'equal', 'weighted', 'weight', 'enable', 'drain', 'fail', 'restore'].includes(action)
                    || !Number.isInteger(index) || index < 1 || index > 5
                    || !Number.isInteger(weight) || weight < 1 || weight > 100) throw Error();
                if (busy) {
                    res.writeHead(409).end('Another lab operation is running');
                    return;
                }
                execFile('just', ['lab', '--session', session, 'exec', '--', 'python3', '-B',
                    '/tmp/yanet/l3b-demo/web.py', scheduler, action, String(index), String(weight)],
                { timeout: 105000 }, (error, stdout, stderr) => {
                    busy = false;
                    if (error) {
                        server.config.logger.error(stdout + stderr);
                        const stages = [...(stdout + stderr).matchAll(/lab-stage:(lock|cleanup|revision|mutation|weights|probe|reset|traffic|status)\b/g)];
                        const stage = stages.at(-1)?.[1] ?? 'guest';
                        const detail = stage === 'lock' ? 'Another demo holds the guest lock.' :
                            stage === 'cleanup' ? 'Probe cleanup in progress. Retry shortly.' :
                            'Completion uncertain. Check the current state and Vite log.';
                        res.writeHead(502).end(`${action} failed at ${stage}. ${detail}`);
                        return;
                    }
                    try {
                        if (!validBatch(stdout, scheduler)) throw Error('Incomplete guest response');
                    } catch {
                        res.writeHead(502).end('Invalid guest response. Check the current state before retrying.');
                        return;
                    }
                    res.writeHead(200, { 'Content-Type': 'application/json' }).end(stdout);
                });
                busy = true;
            } catch {
                res.writeHead(400).end();
            }
        });
    },
});
