import { execFile } from 'node:child_process';
import type { Plugin } from 'vite';

const counter = (value: unknown) => typeof value === 'string' && /^\d+$/.test(value);
const natural = (value: number) => Number.isSafeInteger(value) && value >= 0;
const flag = (value: unknown) => value === null || typeof value === 'boolean';

const validJob = (job: Record<string, unknown>) =>
    typeof job.id === 'string' && /^[a-f0-9]{32}$/.test(job.id)
    && (job.state === 'running' || job.state === 'done'
        || (job.state === 'failed' && typeof job.stage === 'string' && /^[a-z]{1,32}$/.test(job.stage)));

const responseStatus = (text: string, scheduler: string, action: string) => {
    const batch = JSON.parse(text);
    if (action === 'sample' && validJob(batch) && batch.state === 'failed') {
        return { id: batch.id, stage: batch.stage };
    }
    if (validJob(batch) && batch.state === 'running') return 202;
    const suffix = scheduler === 'hash' ? '10' : scheduler === 'wrr' ? '11' : '12';
    const valid = batch.vip === '2001:db8:10::' + suffix && counter(batch.revision)
        && (batch.job == null || validJob(batch.job))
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
    if (!valid) throw Error('Incomplete guest response');
    return 200;
};

export const l3bLab = (session: string): Plugin => ({
    name: 'l3b-lab',
    apply: 'serve',
    configureServer(server) {
        let busy: 'launch' | 'sample' | undefined;
        let waiting: (() => void) | undefined;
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
                // The lab supervisor accepts only one exec. Never queue another write.
                if (busy === 'launch' && action === 'sample' && !waiting) {
                    await new Promise<void>(resolve => { waiting = resolve; });
                    if (res.destroyed) return;
                }
                if (busy) {
                    res.writeHead(409).end('Another lab operation is running');
                    return;
                }
                execFile('just', ['lab', '--session', session, 'exec', '--', 'python3', '-B',
                    '/tmp/yanet/l3b-demo/web.py', scheduler, action, String(index), String(weight)],
                { timeout: action === 'sample' ? 105000 : 5000 }, (error, stdout, stderr) => {
                    busy = undefined;
                    waiting?.();
                    waiting = undefined;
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
                    let status;
                    try {
                        status = responseStatus(stdout, scheduler, action);
                    } catch {
                        res.writeHead(502).end('Invalid guest response. Check the current state before retrying.');
                        return;
                    }
                    if (typeof status === 'object') {
                        server.config.logger.error(`sample failed at revision after ${status.id}: ${status.stage}`);
                        res.writeHead(502, {
                            'X-Lab-Job': status.id, 'X-Lab-Stage': status.stage,
                        }).end('Sample failed at revision. Check the current state and guest log.');
                        return;
                    }
                    res.writeHead(status, { 'Content-Type': 'application/json' }).end(stdout);
                });
                busy = action === 'sample' ? 'sample' : 'launch';
            } catch {
                res.writeHead(400).end();
            }
        });
    },
});
