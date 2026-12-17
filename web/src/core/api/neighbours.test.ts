import { afterEach, expect, it, vi } from 'vitest';
import { neighbours } from './neighbours';

afterEach(() => vi.unstubAllGlobals());

it('removes exact keys for selected links and unscoped neighbours in one request', async () => {
    const fetch = vi.fn().mockResolvedValue(new Response('{}'));
    vi.stubGlobal('fetch', fetch);
    await neighbours.removeNeighbours('static', [
        { next_hop: 'fe80::2', ifindex: 101, device: 'vx1' },
        { next_hop: 'fe80::2', ifindex: 102, device: 'vx2' },
        { next_hop: '192.0.2.1' },
    ]);
    expect(fetch).toHaveBeenCalledOnce();
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({
        table: 'static',
        keys: [
            { next_hop: 'fe80::2', ifindex: 101 },
            { next_hop: 'fe80::2', ifindex: 102 },
            { next_hop: '192.0.2.1', ifindex: 0 },
        ],
    });
});
