import { execFile } from 'node:child_process';
import type { Plugin } from 'vite';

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
                    || !['sample', 'reset', 'equal', 'weighted', 'weight', 'enable', 'drain', 'check', 'fail', 'restore'].includes(action)
                    || !Number.isInteger(index) || index < 1 || index > 5
                    || !Number.isInteger(weight) || weight < 1 || weight > 100) throw Error();
                if (busy) {
                    res.writeHead(409).end('Another lab operation is running');
                    return;
                }
                busy = true;
                execFile('just', ['lab', '--session', session, 'exec', '--', 'python3', '-B',
                    '/mnt/yanet2/lab/scenarios/l3b-five-reals/web.py', scheduler, action, String(index), String(weight)],
                { timeout: 60000 }, (error, stdout, stderr) => {
                    busy = false;
                    if (error) {
                        server.config.logger.error(stdout + stderr);
                        res.writeHead(502).end('Check the lab session and Vite log. Stop the terminal demo first.');
                        return;
                    }
                    res.writeHead(200, { 'Content-Type': 'application/json' }).end(stdout);
                });
            } catch {
                res.writeHead(400).end();
            }
        });
    },
});
