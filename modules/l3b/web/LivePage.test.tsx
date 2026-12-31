import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import LivePage from './LivePage';

vi.mock('@yanet/core/gateways', () => ({ useGateways: () => ({ activeGateway: { baseUrl: '' } }) }));

const burst = {
    revision: '2', vip: '2001:db8:10::11', validMs: 2000, total: 40, elapsed: 0.1, errors: 0,
    counts: [8, 8, 8, 8, 8],
    reals: Array.from({ length: 5 }, (_, i) => ({
        ip: '192.0.2.' + (11 + i), packets: '120', weight: 1, selector: 1,
        admin: true, health: true, enabled: true, blocked: false,
    })),
};

const tick = async (ms: number) => {
    await act(async () => { await vi.advanceTimersByTimeAsync(ms); });
};

describe('Live lab polling', () => {
    beforeEach(() => {
        vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
        vi.stubEnv('VITE_L3B_LAB', 'l3b-live');
    });

    afterEach(() => {
        cleanup();
        vi.useRealTimers();
        vi.unstubAllEnvs();
        vi.unstubAllGlobals();
    });

    it('blocks changes without checks while still showing unexpired admission and known DOWN recovery', async () => {
        const unknown = burst.reals.map(real => ({ ...real, health: null }));
        const down = burst.reals.map(real => ({ ...real, health: false, enabled: false }));
        vi.stubGlobal('fetch', vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json({ ...burst, reals: unknown }))
            .mockResolvedValueOnce(Response.json({ ...burst, reals: down })));
        render(<LivePage />);
        await tick(0);
        expect(screen.getByRole('status')).toHaveTextContent('Stale');
        expect(screen.getAllByText('STALE')).toHaveLength(5);
        expect(screen.getByText('5 / 5')).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        await tick(500);
        expect(screen.getByRole('status')).toHaveTextContent('Live');
        expect(screen.getByText('0 / 5')).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeEnabled();
    });

    it('requires a measurement started after a lost write response before allowing another write', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockImplementationOnce(() => new Promise((_, reject) => {
                setTimeout(() => reject(Error('reply lost')), 600);
            }))
            .mockImplementationOnce(() => new Promise(resolve => {
                setTimeout(() => resolve(Response.json(burst)), 200);
            }))
            .mockResolvedValueOnce(Response.json(burst));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(700);
        expect(screen.getByRole('alert')).toHaveTextContent('reply lost');
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        await tick(500);
        expect(screen.getByText('Reset VIP')).toBeEnabled();
        expect(exchange.mock.calls.map(([, init]) => JSON.parse(String(init?.body)).action))
            .toEqual(['sample', 'reset', 'sample', 'sample']);
    });

    it('waits for coherent metadata without counting a pending publication as a burst', async () => {
        const id = 'a'.repeat(32);
        const pending = { id, state: 'running' };
        vi.stubGlobal('fetch', vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json(pending, { status: 202 }))
            .mockResolvedValueOnce(Response.json(pending, { status: 202 }))
            .mockResolvedValueOnce(Response.json({ ...burst, revision: '3', job: { id, state: 'done' } })));
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('Equal weights'));
        await tick(500);
        expect(screen.queryByRole('alert')).toBeNull();
        expect(screen.getByRole('status')).not.toHaveTextContent('Disconnected');
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        await tick(500);
        expect(screen.getByText(/applied revision 3/)).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeEnabled();
    });

    // Verifies that a slow command cannot stop bursts or overwrite a newer sample.
    it('sends Drain immediately and ignores its late synchronous reply', async () => {
        const exchange = vi.fn<typeof fetch>().mockImplementation(async (_, init) => {
            if (JSON.parse(String(init?.body)).action === 'drain') {
                await new Promise(resolve => setTimeout(resolve, 4000));
                return Response.json({ ...burst, revision: '1' });
            }
            return Response.json({ ...burst, counts: [10, 8, 8, 8, 6] });
        });
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByRole('button', { name: 'Drain real-1' }));
        expect(JSON.parse(String(exchange.mock.calls[1][1]?.body)).action).toBe('drain');
        await tick(2600);
        expect(screen.getByText(/last 6 bursts/)).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        expect(document.querySelector('.l3-live')).not.toHaveClass('is-paused');
        await tick(1400);
        expect(screen.getByText(/applied revision 2/)).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeEnabled();
    });

    // Verifies that a rejected poll cannot supersede a synchronous guest reply.
    it('shows a polling outage and accepts the fresh synchronous result', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockImplementationOnce(() => new Promise(resolve => {
                setTimeout(() => resolve(Response.json({ ...burst, revision: '3' })), 800);
            }))
            .mockResolvedValueOnce(new Response('busy', { status: 409 }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(500);
        expect(screen.getByRole('status')).toHaveTextContent('Disconnected');
        expect(screen.getByRole('alert')).toHaveTextContent('409');
        await tick(300);
        expect(screen.getByText(/applied revision 3/)).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeEnabled();
        expect(screen.queryByRole('alert')).toBeNull();
    });

    // Verifies that reloading during a change cannot enable another writer.
    it('keeps transition bursts separate until a confirmed post-change sample', async () => {
        const id = 'a'.repeat(32);
        const running = { ...burst, job: { id, state: 'running' } };
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(running))
            .mockResolvedValueOnce(Response.json(running))
            .mockResolvedValueOnce(Response.json({ ...burst, job: { id, state: 'done' } }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        expect(screen.getByText('WLC')).toBeDisabled();
        await tick(500);
        expect(screen.getByText(/Transition/)).toBeInTheDocument();
        expect(screen.queryByText(/applied revision/)).toBeNull();
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        await tick(500);
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        expect(screen.getByText('Reset VIP')).toBeEnabled();
    });

    // A failed readback can leave CURRENT behind the operator, including on reload.
    it.each([false, true])('reports a failed job without a valid sample (reload: %s)', async reload => {
        const id = 'd'.repeat(32);
        const exchange = vi.fn<typeof fetch>();
        if (!reload) {
            exchange.mockResolvedValueOnce(Response.json(burst))
                .mockResolvedValueOnce(Response.json({ id, state: 'running' }, { status: 202 }));
        }
        exchange.mockImplementation(async () => new Response('Sample unavailable', {
            status: 502, headers: { 'X-Lab-Job': id, 'X-Lab-Stage': 'weights' },
        }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        if (!reload) {
            fireEvent.click(screen.getByText('Equal weights'));
            await tick(500);
        }
        expect(screen.getByText(/Failed at weights\. Change may have applied/)).toBeInTheDocument();
        expect(screen.getByRole('status')).toHaveTextContent('Disconnected');
        expect(screen.getByText('WLC')).toBeEnabled();
        expect(screen.queryByText('Reset VIP')).toBeNull();
        await tick(500);
        expect(exchange.mock.calls.filter(([, init]) => JSON.parse(String(init?.body)).action !== 'sample'))
            .toHaveLength(reload ? 0 : 1);
    });

    it('warns when the first valid sample after reload already contains a failed job', async () => {
        const job = { id: 'e'.repeat(32), state: 'failed', stage: 'weights' };
        vi.stubGlobal('fetch', vi.fn<typeof fetch>().mockResolvedValueOnce(Response.json({ ...burst, job })));
        render(<LivePage />);
        await tick(0);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed at weights. Change may have applied');
        expect(screen.getByRole('status')).toHaveTextContent('Live');
    });

    // Verifies that a failed confirmation after reload does not imply a rollback.
    it('warns when a previously observed weight change fails after reload', async () => {
        const id = 'a'.repeat(32);
        vi.stubGlobal('fetch', vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json({ ...burst, job: { id, state: 'running' } }))
            .mockResolvedValueOnce(Response.json({ ...burst, job: { id, state: 'failed', stage: 'weights' } })));
        render(<LivePage />);
        await tick(0);
        await tick(500);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed at weights. Change may have applied');
        expect(screen.getByText('Reset VIP')).toBeEnabled();
    });

    // Verifies that a poll queued before acceptance can deliver the matching outcome.
    it('recognizes the job ID received while a poll was in flight', async () => {
        const id = 'b'.repeat(32);
        vi.stubGlobal('fetch', vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockImplementationOnce(() => new Promise(resolve => {
                setTimeout(() => resolve(Response.json({ id, state: 'running' }, { status: 202 })), 600);
            }))
            .mockImplementationOnce(() => new Promise(resolve => {
                const job = { id, state: 'failed', stage: 'mutation' };
                setTimeout(() => resolve(Response.json({ ...burst, job })), 200);
            })));
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByRole('button', { name: 'Drain real-1' }));
        await tick(700);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed at mutation. Change may have applied');
        expect(screen.getByText('Reset VIP')).toBeEnabled();
    });

    // Verifies that a stale running marker cannot trap the user on an unreachable VIP.
    it('allows switching after timeout but keeps stale writes disabled', async () => {
        const id = 'c'.repeat(32);
        vi.stubGlobal('fetch', vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json({ id, state: 'running' }, { status: 202 }))
            .mockResolvedValueOnce(Response.json({ ...burst, job: { id, state: 'running' } }))
            .mockRejectedValue(Error('disconnected')));
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(109_900);
        expect(screen.getByText('WLC')).toBeDisabled();
        await tick(100);
        expect(screen.getByText(/Timed out/)).toBeInTheDocument();
        expect(screen.getByText('WLC')).toBeEnabled();
        expect(screen.getByText('Reset VIP')).toBeDisabled();
    });

    // Verifies that a missing completion cannot lock the controls indefinitely.
    it('releases the controls after timeout without replaying the write', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json({ id: 'a'.repeat(32), state: 'running' }, { status: 202 }))
            .mockImplementation(async () => Response.json(burst));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(109_900);
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        await tick(100);
        expect(screen.getByRole('alert')).toHaveTextContent('Timed out');
        expect(screen.getByText('Reset VIP')).toBeEnabled();
        expect(exchange.mock.calls.filter(([, init]) => JSON.parse(String(init?.body)).action === 'reset')).toHaveLength(1);
    });

    // Verifies that only the matching result ends the mutation and freshness is per burst.
    it('keeps measuring and expires health independently during a guest change', async () => {
        const id = 'a'.repeat(32);
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json({ id, state: 'running' }, { status: 202 }))
            .mockResolvedValueOnce(Response.json({ ...burst, job: { id: 'b'.repeat(32), state: 'done' } }))
            .mockResolvedValueOnce(Response.json({ ...burst, validMs: 200, job: { id, state: 'running' } }))
            .mockResolvedValueOnce(Response.json({
                ...burst, validMs: 400, job: { id, state: 'done' }, counts: [0, 10, 10, 10, 10],
                reals: burst.reals.map((real, i) => i ? real : { ...real, admin: false, enabled: false }),
            }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByRole('button', { name: 'Drain real-1' }));
        await tick(500);
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        await tick(700);
        expect(screen.getByRole('status')).toHaveTextContent('Stale');
        expect(document.querySelector('.l3-live')).toHaveClass('is-paused');
        await tick(300);
        expect(screen.getByRole('button', { name: 'Enable real-1' })).toBeEnabled();
        expect(screen.getByRole('status')).toHaveTextContent('Live');
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        await tick(400);
        expect(screen.getByRole('status')).toHaveTextContent('Stale');
    });

    // Verifies that a failed worker releases controls without replaying the write.
    it('reports the guest failure and accepts another command', async () => {
        const id = 'c'.repeat(32);
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json({ id, state: 'running' }, { status: 202 }))
            .mockResolvedValueOnce(Response.json({ ...burst, job: { id, state: 'failed', stage: 'reset' } }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(500);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed at reset');
        expect(screen.getByText('Reset VIP')).toBeEnabled();
        expect(exchange.mock.calls.map(([, init]) => JSON.parse(String(init?.body)).action))
            .toEqual(['sample', 'reset', 'sample']);
    });

    // Verifies that a slow exchange cannot extend a sample or pollute recovery.
    it('sends JSON, expires in flight and recovers on a fresh same-VIP timeout burst', async () => {
        const disabled = {
            ...burst, errors: 40, counts: [0, 0, 0, 0, 0],
            reals: burst.reals.map(real => ({ ...real, admin: false, enabled: false })),
        };
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json({ ...burst, validMs: 600 }))
            .mockImplementationOnce(() => new Promise(resolve => {
                setTimeout(() => resolve(Response.json({ ...burst, validMs: 200 })), 250);
            }))
            .mockResolvedValueOnce(Response.json(disabled));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        const [url, init] = exchange.mock.calls[0];
        expect(url).toBe('/api/l3b-lab/Exchange');
        expect(init?.method).toBe('POST');
        expect(new Headers(init?.headers).get('content-type')).toBe('application/json');
        expect(JSON.parse(String(init?.body))).toEqual({ scheduler: 'wrr', action: 'sample', index: 1, weight: 1 });
        expect(screen.getByRole('status')).toHaveTextContent('Live');
        await tick(600);
        expect(screen.getByRole('status')).toHaveTextContent('Stale');
        await tick(150);
        expect(screen.getByRole('status')).toHaveTextContent('Stale');
        expect(screen.getByText('Reset VIP')).toBeDisabled();
        await tick(500);
        expect(screen.getByRole('status')).toHaveTextContent('Live');
        expect(screen.getByText('Reset VIP')).toBeEnabled();
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        expect(screen.getByText(/WRR · \[2001:db8:10::11\]/)).toBeInTheDocument();
    });

    // Verifies that cleanup without a revision change starts a new distribution.
    it('drops pre-cleanup counts when a fence disappears', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json({
                ...burst, reals: burst.reals.map((real, i) => ({ ...real, blocked: i === 0 })),
            }))
            .mockResolvedValueOnce(Response.json(burst));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        expect(screen.getByText('Restore')).toBeEnabled();
        await tick(500);
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        expect(screen.queryByText('Restore')).toBeNull();
    });

    // Verifies that a new poll cannot renew a queued command's original deadline.
    it('discards an expired reset even when the background request succeeds', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json({ ...burst, validMs: 550 }))
            .mockImplementationOnce(() => new Promise(resolve => {
                setTimeout(() => resolve(Response.json(burst)), 100);
            }))
            .mockResolvedValueOnce(Response.json(burst));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        await tick(500);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(110);
        expect(exchange).toHaveBeenCalledTimes(3);
        expect(JSON.parse(String(exchange.mock.calls[2][1]?.body)).action).toBe('sample');
        expect(screen.getByRole('alert')).toHaveTextContent('Sample expired');
    });

    // Verifies that a scheduler switch redirects mutations and expires WLC evidence.
    it('drains real 2 on WLC after leaving WRR and hides expired runtime state', async () => {
        const wlc = { ...burst, vip: '2001:db8:10::12', freshness: 1 };
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json(wlc))
            .mockResolvedValueOnce(Response.json({
                ...wlc, validMs: 300, counts: [10, 0, 10, 10, 10],
                reals: wlc.reals.map((real, i) => i === 1 ? { ...real, admin: false, enabled: false, selector: 0 } : real),
            }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('WLC'));
        await tick(0);
        expect(JSON.parse(String(exchange.mock.calls[1][1]?.body))).toMatchObject({ scheduler: 'wlc', action: 'sample' });
        expect(screen.getByText(/WLC · \[2001:db8:10::12\]/)).toBeInTheDocument();
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', { name: 'Drain real-2' }));
        await tick(0);
        expect(JSON.parse(String(exchange.mock.calls[2][1]?.body))).toEqual({
            scheduler: 'wlc', action: 'drain', index: 2, weight: 1,
        });
        expect(screen.getByRole('button', { name: 'Enable real-2' })).toBeEnabled();
        expect(screen.getByText(/Sample: Fresh/)).toBeInTheDocument();
        await tick(300);
        expect(screen.getByText(/Sample: Stale/)).toBeInTheDocument();
        expect(screen.queryByText(/Admin (on|off)/)).toBeNull();
        expect(screen.getAllByText(/→ —/)).toHaveLength(5);
    });

    // Verifies that Enter addresses the edited real on the selected VIP.
    it('sets weight 17 on WLC real 3', async () => {
        const wlc = { ...burst, vip: '2001:db8:10::12' };
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json(wlc))
            .mockResolvedValueOnce(Response.json({
                ...wlc, revision: '3', reals: wlc.reals.map((real, i) => i === 2 ? { ...real, weight: 17 } : real),
            }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        fireEvent.click(screen.getByText('WLC'));
        await tick(0);
        const input = screen.getByLabelText('Weight real-3');
        fireEvent.change(input, { target: { value: '17' } });
        fireEvent.keyDown(input, { key: 'Enter' });
        await tick(0);
        expect(JSON.parse(String(exchange.mock.calls[2][1]?.body))).toEqual({
            scheduler: 'wlc', action: 'weight', index: 3, weight: 17,
        });
        expect(screen.getByLabelText('Weight real-3')).toHaveValue(17);
    });

    // Verifies that an unexpired but superseded sample cannot authorize a write.
    it('rejects a pending drain when eligibility becomes unknown and clears the error on switch', async () => {
        const changed = {
            ...burst, reals: burst.reals.map((real, i) => i === 0 ? { ...real, enabled: null, health: null } : real),
        };
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockImplementationOnce(() => new Promise(resolve => {
                setTimeout(() => resolve(Response.json(changed)), 100);
            }))
            .mockResolvedValueOnce(Response.json(changed))
            .mockResolvedValueOnce(Response.json({ ...burst, vip: '2001:db8:10::10' }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        await tick(500);
        fireEvent.click(screen.getByRole('button', { name: 'Drain real-2' }));
        await tick(110);
        expect(JSON.parse(String(exchange.mock.calls[2][1]?.body)).action).toBe('sample');
        expect(screen.getByRole('alert')).toHaveTextContent('pool changed');
        expect(screen.getByText('— / 5')).toBeInTheDocument();
        expect(screen.getByText(/→ —/)).toBeInTheDocument();
        fireEvent.click(screen.getByText('HASH'));
        await tick(0);
        expect(screen.queryByRole('alert')).toBeNull();
        expect(screen.getByText(/HASH · \[2001:db8:10::10\]/)).toBeInTheDocument();
    });

    // Verifies that spontaneous pool changes reset the distribution without a write.
    it('starts a new window when a probe fails without a fence', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockResolvedValueOnce(Response.json({
                ...burst, reals: burst.reals.map((real, i) => i === 0 ? { ...real, health: false, enabled: false } : real),
            }));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        await tick(500);
        expect(screen.getByText('DOWN')).toBeInTheDocument();
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
    });

    // Verifies that a queued mutation loses its authorization on a poll failure.
    it('discards a reset queued while the background request fails', async () => {
        const exchange = vi.fn<typeof fetch>()
            .mockResolvedValueOnce(Response.json(burst))
            .mockImplementationOnce(() => new Promise((_, reject) => {
                setTimeout(() => reject(Error('disconnected')), 100);
            }))
            .mockResolvedValueOnce(Response.json(burst));
        vi.stubGlobal('fetch', exchange);
        render(<LivePage />);
        await tick(0);
        await tick(500);
        fireEvent.click(screen.getByText('Reset VIP'));
        await tick(110);
        expect(exchange).toHaveBeenCalledTimes(3);
        expect(JSON.parse(String(exchange.mock.calls[2][1]?.body)).action).toBe('sample');
        expect(screen.getByRole('alert')).toHaveTextContent('Sample expired');
    });
});
