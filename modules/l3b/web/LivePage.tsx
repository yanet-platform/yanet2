import { useEffect, useRef, useState } from 'react';
import { useGateways } from '@yanet/core/gateways';
import './live.scss';

const modes = {
    wrr: 'Weighted round robin',
    hash: 'Flow hash',
    wlc: 'Weighted least connections',
};
type Scheduler = keyof typeof modes;
interface Command {
    scheduler: Scheduler;
    action: 'sample' | 'weight' | 'weighted' | 'equal' | 'reset' | 'enable' | 'drain' | 'fail' | 'restore';
    index?: number;
    weight?: number;
}
interface Batch {
    job?: { id: string; state: 'running' | 'done' | 'failed'; stage?: string } | null;
    validMs: number;
    vip: string;
    counts: number[];
    total: number;
    elapsed: number;
    errors: number;
    revision: string;
    freshness?: number;
    reals: {
        ip: string;
        packets: string;
        weight: number;
        selector: number | null;
        admin: boolean;
        blocked: boolean;
        health: boolean | null;
        enabled: boolean | null;
    }[];
}

const hasChecks = (batch: Batch) => batch.reals.some(real => real.health != null);

const failure = (stage?: string) =>
    `Failed at ${stage}. Change may have applied. Check the current state and guest log.`;

const samePool = (a: Batch, b: Batch) =>
    a.job?.state !== 'running' && b.job?.state !== 'running'
    && a.vip === b.vip && a.revision === b.revision && a.reals.every((real, i) => {
        const other = b.reals[i];
        return real.blocked === other.blocked && real.admin === other.admin
            && real.health === other.health && real.enabled === other.enabled;
    });

const LivePage = () => {
    const { activeGateway } = useGateways();
    const available = import.meta.env.DEV && import.meta.env.VITE_L3B_LAB && !activeGateway?.baseUrl;
    const root = useRef<HTMLDivElement>(null);
    const pending = useRef<{ command: Command; expiresAt: number; source?: Batch } | null>(null);
    const wake = useRef<(() => void) | null>(null);
    const validUntil = useRef(0);
    const [mode, setMode] = useState<Scheduler>('wrr');
    const [history, setHistory] = useState<Batch[]>([]);
    const [busy, setBusy] = useState(false);
    const [error, setError] = useState('');
    const [actionError, setActionError] = useState('');
    const [fullscreenError, setFullscreenError] = useState('');
    const [stale, setStale] = useState(false);
    const [paused, setPaused] = useState(false);

    useEffect(() => {
        if (!available) return;
        let scheduler: Scheduler = 'wrr';
        setMode(scheduler);
        setBusy(false);
        setError('');
        setStale(false);
        setActionError('');
        setHistory([]);
        pending.current = null;
        validUntil.current = 0;
        let latest: Batch | undefined;
        let stopped = false;
        let timer: number;
        let expiry: number;
        let limit: number;
        let sampling = false;
        let change: Command | undefined;
        let jobId: string | undefined;
        let publishing: string | undefined;
        let generation = 0;
        const controllers = new Set<AbortController>();

        const expectedJob = () => {
            const observed = latest?.job;
            return change ? jobId : publishing ?? (observed?.state === 'running' ? observed.id : undefined);
        };

        const request = async (command: Command) => {
            const controller = new AbortController();
            controllers.add(controller);
            const timeout = window.setTimeout(() => controller.abort(), 110_000);
            try {
                const response = await fetch('/api/l3b-lab/Exchange', {
                    method: 'POST',
                    mode: 'same-origin',
                    signal: controller.signal,
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ index: 1, weight: 1, ...command }),
                });
                if (!response.ok) {
                    const id = response.headers.get('X-Lab-Job');
                    const stage = response.headers.get('X-Lab-Stage');
                    if (!stopped && command.action === 'sample' && id && stage
                        && (id === expectedJob() || (!latest && !change && !publishing))) {
                        finish(failure(stage));
                        validUntil.current = 0;
                        setStale(true);
                    }
                    const detail = await response.text();
                    throw new Error(`HTTP ${response.status}: ${detail || response.statusText}`);
                }
                return { status: response.status, data: await response.json() };
            } finally {
                window.clearTimeout(timeout);
                controllers.delete(controller);
            }
        };

        const finish = (reason?: string) => {
            window.clearTimeout(limit);
            setActionError(reason && change ? `${scheduler.toUpperCase()} ${change.action}: ${reason}` : reason ?? '');
            change = undefined;
            jobId = undefined;
            setBusy(false);
        };

        const uncertain = (reason: string) => {
            generation++;
            validUntil.current = 0;
            setStale(true);
            finish(reason);
        };

        const display = (batch: Batch, started: number, reset: boolean) => {
            latest = batch;
            setMode(scheduler);
            setError('');
            const expired = performance.now() >= validUntil.current;
            const deadline = started + batch.validMs;
            validUntil.current = hasChecks(batch) ? deadline : 0;
            const remaining = deadline - performance.now();
            setStale(remaining <= 0);
            window.clearTimeout(expiry);
            expiry = window.setTimeout(() => setStale(true), Math.max(0, remaining));
            setHistory(previous => {
                const last = previous[previous.length - 1];
                if (reset || expired || remaining <= 0 || !last || !samePool(last, batch)) return [batch];
                return [...previous.slice(-19), batch];
            });
        };

        const submit = async (command: Command) => {
            change = command;
            setActionError('');
            const before = latest;
            const started = performance.now();
            limit = window.setTimeout(() => uncertain('Timed out. Check the current state before retrying.'), 110_000);
            try {
                const { status, data } = await request(command);
                if (stopped || change !== command) return;
                if (status === 202) {
                    jobId = data.id;
                    return;
                }
                // During a rolling upgrade the old guest still replies with a synchronous burst.
                if (before === latest) display(data, started, true);
                finish();
            } catch (reason) {
                if (!stopped && change === command) uncertain(String(reason));
            }
        };

        const poll = async () => {
            const queued = pending.current;
            const command = queued?.command;
            pending.current = null;
            if (queued && queued.command.action !== 'sample') {
                if (performance.now() >= Math.min(queued.expiresAt, validUntil.current)
                    || !queued.source || !latest || !samePool(queued.source, latest)) {
                    setActionError('Sample expired or pool changed. Retry after the next live update.');
                    setBusy(false);
                    timer = window.setTimeout(poll, 0);
                    return;
                }
                void submit(queued.command);
                timer = window.setTimeout(poll, 500);
                return;
            }
            if (command) {
                if (command.scheduler !== scheduler) setActionError('');
                scheduler = command.scheduler;
            }
            sampling = true;
            const before = generation;
            try {
                const started = performance.now();
                const { status, data } = await request({ scheduler, action: 'sample' });
                if (stopped || before !== generation) return;
                if (status === 202) {
                    publishing = data.id;
                    validUntil.current = 0;
                    setError('');
                    setStale(true);
                    return;
                }
                const batch: Batch = data;
                const job = batch.job;
                const completed = job && job.id === expectedJob() && job.state !== 'running';
                publishing = undefined;
                if (!latest && !change && job?.state === 'failed') setActionError(failure(job.stage));
                display(batch, started, !!command || !!completed);
                if (completed && job) {
                    finish(job.state === 'failed' ? failure(job.stage) : undefined);
                }
            } catch (reason) {
                if (stopped) return;
                setError(String(reason));
                if (!change && latest?.job?.state !== 'running') {
                    validUntil.current = 0;
                    window.clearTimeout(expiry);
                    setMode(scheduler);
                    setHistory([]);
                }
            } finally {
                sampling = false;
                if (command) setBusy(false);
                if (!stopped) timer = window.setTimeout(poll, pending.current ? 0 : 500);
            }
        };
        wake.current = () => {
            if (sampling) return;
            window.clearTimeout(timer);
            void poll();
        };
        timer = window.setTimeout(poll, 0);
        return () => {
            stopped = true;
            wake.current = null;
            for (const controller of controllers) controller.abort();
            window.clearTimeout(timer);
            window.clearTimeout(limit);
            window.clearTimeout(expiry);
        };
    }, [available]);

    if (!available) return <p>Open the local gateway in a VITE_L3B_LAB dev session.</p>;
    const batch = history[history.length - 1];
    const unavailable = stale || (batch && !hasChecks(batch));
    const transitioning = batch?.job?.state === 'running';
    const applying = busy || (transitioning && !stale);
    const send = (action: Command['action'], index = 1, weight = 1, scheduler = mode) => {
        if (applying || pending.current) return;
        if (action !== 'sample' && (stale || performance.now() >= validUntil.current)) return;
        pending.current = { command: { scheduler, action, index, weight }, expiresAt: validUntil.current, source: batch };
        setBusy(true);
        wake.current?.();
    };
    const total = history.reduce((n, b) => n + b.total - b.errors, 0);
    const errors = history.reduce((n, b) => n + b.errors, 0);
    const colors = ['#68ebc9', '#77b8ff', '#ba9bff', '#ffb46d', '#fb93bb'];
    const shares = colors.map((_, i) => history.reduce((n, b) => n + b.counts[i], 0) / (total || 1));
    const rate = batch?.elapsed ? Math.round(batch.total / batch.elapsed) : '—';

    return <div ref={root} className={`l3-live ${paused || stale ? 'is-paused' : ''}`}>
        <div className="l3-stage">
            <header>
                <div><small>YANET₂　 /　 QEMU LAB</small><h1>L3 Balancer</h1></div>
                <div className="l3-switch">
                    {(Object.keys(modes) as Scheduler[]).map(key =>
                        <button key={key} aria-pressed={mode === key} disabled={applying}
                            onClick={() => send('sample', 1, 1, key)}>{key.toUpperCase()}</button>)}
                </div>
                <button onClick={() => setPaused(!paused)}>{paused ? 'Animate' : 'Pause motion'}</button>
                <button disabled={!document.fullscreenEnabled} onClick={async () => {
                    try {
                        if (document.fullscreenElement) await document.exitFullscreen();
                        else await root.current?.requestFullscreen();
                        setFullscreenError('');
                    } catch {
                        setFullscreenError('Fullscreen unavailable. Check your browser permissions.');
                    }
                }}>
                    Fullscreen
                </button>
            </header>
            <div className="l3-strip">
                <div><small>LAST BURST</small><b>{rate} <span>req/s</span></b></div>
                <div><small>HTTP 200</small><b>{total.toLocaleString()}</b></div>
                <div><small>ERRORS</small><b>{errors}</b></div>
                <div><small>ELIGIBLE</small><b>{batch && !stale && batch.reals.every(r => r.enabled != null) ? batch.reals.filter(r => r.enabled).length : '—'} / 5</b></div>
                <div role="status">{error ? 'Disconnected' : unavailable ? 'Stale' : applying ? 'Applying…' : batch ? '● Live' : 'Connecting…'}</div>
            </div>
            {actionError && <p role="alert">{actionError}</p>}
            {fullscreenError && <p role="alert">{fullscreenError}</p>}
            {error && <p role="alert">{error}</p>}
            {batch && <fieldset disabled={applying || unavailable || !!error}>
                <div className="l3-controls">
                    <strong>{modes[mode]}</strong>
                    <button onClick={() => send('equal')}>Equal weights</button>
                    <button onClick={() => send('weighted')}>10 : 5 : 3 : 1 : 1</button>
                    <span>{transitioning ? 'Transition · last burst only' :
                        `${stale ? 'Last applied' : 'Operator · applied'} revision ${batch.revision}`}</span>
                    <button onClick={() => send('reset')}>Reset VIP</button>
                </div>
                <div className="l3-map">
                    <small>CLIENT　 /　 TCP + HTTP</small>
                    <svg className="l3-inlet" viewBox="0 0 12 30" aria-hidden="true">
                        <path d="M6 0V30" stroke="#68ebc9" strokeWidth="2" opacity=".3"/>
                        {batch.total > 0 && <path d="M6 0V30" className="l3-flow" stroke="#68ebc9"
                            pathLength="100" strokeDasharray="9 41" strokeWidth="4"/>}
                    </svg>
                    <div className="l3-vip">{mode.toUpperCase()} · [{batch.vip}]:18080
                        {mode === 'wlc' && <span> · Sample: {stale ? 'Stale' : ['Unknown', 'Fresh', 'Degraded', 'Fallback'][batch.freshness ?? 0]}</span>}
                    </div>
                    <svg viewBox="0 0 1000 124" preserveAspectRatio="none" aria-hidden="true">
                        {shares.map((share, i) => {
                            const path = `M500 0 C500 72 ${100 + i * 200} 48 ${100 + i * 200} 124`;
                            return <g key={i} stroke={colors[i]} fill="none">
                                <path d={path} opacity=".35" strokeWidth={1 + 12 * share}/>
                                {batch.counts[i] > 0 && <path d={path} className="l3-flow" pathLength="100"
                                    strokeWidth="3" strokeDasharray={`1 ${100 / Math.ceil(12 * share) - 1}`}/>}
                            </g>;
                        })}
                    </svg>
                </div>
                <div className="l3-cards">
                    {batch.reals.map((real, i) => <section key={real.ip} className={stale || real.enabled !== false ? '' : 'l3-unavailable'}
                        style={{ borderColor: stale || real.enabled == null ? 'var(--edge)' : real.enabled ? colors[i] : '#ed7178' }}>
                        <strong>real-{i + 1}</strong>
                        <small className={stale || real.enabled == null || real.health == null ? 'l3-stale' : real.enabled ? '' : 'l3-down'}>
                            {stale || real.enabled == null || real.health == null ? 'STALE' : !real.admin ? 'DRAIN' : real.health === false ? 'DOWN' : real.enabled ? 'UP' : 'WAIT'}
                        </small>
                        <div>{real.ip}</div>
                        <b style={{ color: colors[i] }}>{total ? `${(100 * shares[i]).toFixed(1)}%` : '—'}</b>
                        <svg viewBox="0 0 100 32" preserveAspectRatio="none" aria-label="Share by burst">
                            {history.map((b, j) => {
                                const height = 32 * b.counts[i] / (b.total - b.errors || 1);
                                return <rect key={j} x={5 * (20 - history.length + j)} y={32 - height}
                                    width="4" height={height} rx="1" fill={colors[i]}/>;
                            })}
                        </svg>
                        <div>{real.packets} forwarded</div>
                        <div>Check {stale || real.health == null ? '?' : real.health ? 'up' : 'down'} · Admin {stale ? '?' : real.admin ? 'on' : 'off'}</div>
                        <label>Weight <input type="number" min="1" max="100" required
                            key={`${mode}-${real.weight}`} defaultValue={real.weight} aria-label={`Weight real-${i + 1}`}
                            title="Enter to apply; blur to cancel"
                            onBlur={e => { e.currentTarget.value = String(real.weight); }}
                            onKeyDown={e => {
                                if (e.key !== 'Enter') return;
                                const input = e.currentTarget;
                                if (!input.reportValidity()) return;
                                if (input.valueAsNumber !== real.weight) send('weight', i + 1, input.valueAsNumber);
                                input.blur();
                            }}/> → {stale || real.enabled == null ? '—' : real.selector ?? '—'}</label>
                        <button aria-label={stale ? undefined : `${real.admin ? 'Drain' : 'Enable'} real-${i + 1}`} onClick={() => send(real.admin ? 'drain' : 'enable', i + 1)}>{stale ? 'Admin —' : real.admin ? 'Drain' : 'Enable'}</button>
                        <button aria-label={stale ? undefined : `${real.blocked ? 'Restore' : 'Fail probe'} real-${i + 1}`} onClick={() => send(real.blocked ? 'restore' : 'fail', i + 1)}>
                            {stale ? 'Probe —' : real.blocked ? 'Restore' : 'Fail probe'}
                        </button>
                    </section>)}
                </div>
            </fieldset>}
            <footer>HTTP shares · last {history.length} bursts　 /　 Forwarded packets · dataplane counters　 /　 Weight (Enter to apply) → selector
                <br/>Fail probe and Restore affect one real. The filter blocks loopback TCP to that listener, including local diagnostics.</footer>
        </div>
    </div>;
};

export default LivePage;
