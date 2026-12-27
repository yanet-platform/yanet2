// @vitest-environment node
import { decodeReadRecordsRequest } from '@yanet/flatbuffers/ring';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { pdumpApi, PDUMP_RATE_PPS_MAX } from './pdump';
import { encodeBatch } from './ringFixture';

describe('pdump capture rate requests', () => {
    const fetchMock = vi.fn();

    beforeEach(() => {
        fetchMock.mockReset().mockResolvedValue({
            ok: true,
            status: 200,
            statusText: 'OK',
            json: async () => ({}),
        });
        vi.stubGlobal('fetch', fetchMock);
    });

    afterEach(() => vi.unstubAllGlobals());

    it.each([undefined, 0, PDUMP_RATE_PPS_MAX])('preserves rate presence and the exact accepted value %s', async rate => {
        await pdumpApi.setConfig('capture', { rate_pps: rate });
        const body = JSON.parse(fetchMock.mock.calls[0][1].body);
        expect(body).toEqual({ name: 'capture', config: rate === undefined ? {} : { rate_pps: rate } });
    });

    it.each([PDUMP_RATE_PPS_MAX + 1, -1, 0.5, Infinity, NaN])('rejects invalid rate %s before a network request', async rate => {
        await expect(pdumpApi.setConfig('capture', { rate_pps: rate })).rejects.toThrow('Rate must be an integer');
        expect(fetchMock).not.toHaveBeenCalled();
    });
});

describe('pdump capture', () => {
    const fetchMock = vi.fn();

    beforeEach(() => {
        fetchMock.mockReset();
        vi.stubGlobal('fetch', fetchMock);
    });

    afterEach(() => vi.unstubAllGlobals());

    const serveBatch = () => {
        const body = encodeBatch({ data: Uint8Array.of(1) }, { data: Uint8Array.of(2) });
        const frame = new Uint8Array(body.length + 5);
        new DataView(frame.buffer).setUint32(1, body.length);
        frame.set(body, 5);
        const response = new Response(Uint8Array.of(...frame, 1, 0, 0, 0, 1, 0), {
            headers: { 'Content-Type': 'application/x-flatbuffers-stream' },
        });
        fetchMock
            .mockResolvedValueOnce({
                ok: true,
                status: 200,
                statusText: 'OK',
                json: async () => ({ config: { ring_name: 'r0' } }),
            })
            .mockResolvedValueOnce(response);
    };

    it('delivers the configured ring records in batch order', async () => {
        const controller = new AbortController();
        serveBatch();
        const onEnd = vi.fn();
        const onRing = vi.fn();

        const payloads: number[] = [];
        pdumpApi.readCapture('demo', {
            onMessage: record => payloads.push(record.data(0)!), onEnd, onRing,
        }, controller.signal);

        await vi.waitFor(() => expect(onEnd).toHaveBeenCalledTimes(1));
        expect(payloads).toEqual([1, 2]);
        expect(onRing.mock.calls).toEqual([['r0']]);
        expect(fetchMock.mock.calls[0][0]).toBe('/api/modules.pdump.controlplane.pdumppb.v1.PdumpService/ShowConfig');
        const [url, init] = fetchMock.mock.calls[1];
        expect(url).toBe('/api/objects.ring.controlplane.ringfb.v1.RingService/ReadRecords');
        expect(decodeReadRecordsRequest(init.body).name()).toBe('r0');
        expect(init.signal).toBe(controller.signal);
    });

    it('stops between records when the first callback cancels the capture', async () => {
        serveBatch();
        const controller = new AbortController();
        const onMessage = vi.fn(() => controller.abort());
        const onEnd = vi.fn();
        const onError = vi.fn();

        pdumpApi.readCapture('demo', { onMessage, onEnd, onError }, controller.signal);

        await vi.waitFor(() => expect(onMessage).toHaveBeenCalledTimes(1));
        expect(onEnd).not.toHaveBeenCalled();
        expect(onError).not.toHaveBeenCalled();
    });

    it('reports a config that cannot be shown and opens no stream', async () => {
        fetchMock.mockResolvedValueOnce({ ok: false, status: 404, statusText: 'Not Found', text: async () => '' });
        const onError = vi.fn();
        const onRing = vi.fn();

        pdumpApi.readCapture('missing', { onMessage: () => {}, onError, onRing });

        await vi.waitFor(() => expect(onError).toHaveBeenCalledTimes(1));
        expect(onRing).not.toHaveBeenCalled();
        expect(onError.mock.calls[0][0]).toMatchObject({ status: 404 });
        expect(fetchMock).toHaveBeenCalledTimes(1);
    });

    it('stays silent when the capture is aborted while the config is still being shown', async () => {
        const controller = new AbortController();
        fetchMock.mockImplementation(
            (_url: unknown, init: RequestInit) =>
                new Promise((_resolve, reject) => {
                    init.signal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')));
                })
        );
        const onError = vi.fn();
        const onEnd = vi.fn();

        pdumpApi.readCapture('demo', { onMessage: () => {}, onError, onEnd }, controller.signal);
        await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
        controller.abort();
        await new Promise((resolve) => setTimeout(resolve, 0));

        expect(onError).not.toHaveBeenCalled();
        expect(onEnd).not.toHaveBeenCalled();
        expect(fetchMock).toHaveBeenCalledTimes(1);
    });
});
