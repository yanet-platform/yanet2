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
        await tick(500);
        expect(JSON.parse(String(exchange.mock.calls[1][1]?.body))).toMatchObject({ scheduler: 'wlc', action: 'sample' });
        expect(screen.getByText(/WLC · \[2001:db8:10::12\]/)).toBeInTheDocument();
        expect(screen.getByText(/last 1 bursts/)).toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', { name: 'Drain real-2' }));
        await tick(500);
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
        await tick(500);
        const input = screen.getByLabelText('Weight real-3');
        fireEvent.change(input, { target: { value: '17' } });
        fireEvent.keyDown(input, { key: 'Enter' });
        await tick(500);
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
        await tick(500);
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
