// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/modules/pdump/controlplane/pdumpfb/v1';
import {
    decodeDeleteConfigRequest, decodeListConfigsRequest, decodeSetConfigRequest, decodeShowConfigRequest,
} from '@yanet/flatbuffers/pdump';
import { decodeReadRecordsRequest } from '@yanet/flatbuffers/ring';
import { pdumpApi, PDUMP_RATE_PPS_MAX } from './pdump';
import { encodeBatch } from './ringFixture';

/** Return a single binary RPC response over HTTP. */
const reply = (builder: Builder) => new Response(builder.asUint8Array().slice(), {
    headers: { 'Content-Type': 'application/flatbuffers' },
});

/** A complete capture with the default mode and an unlimited rate. */
const capture = (ringName: string) => {
    const builder = new Builder();
    const settings = fb.Config.createConfig(builder, builder.createString(''), 1, 256, builder.createString(ringName), 0n);
    fb.ShowConfigResponse.startShowConfigResponse(builder);
    fb.ShowConfigResponse.addConfig(builder, settings);
    builder.finish(fb.ShowConfigResponse.endShowConfigResponse(builder));
    return reply(builder);
};

describe('pdump configuration', () => {
    const fetchMock = vi.fn();

    beforeEach(() => {
        fetchMock.mockReset();
        vi.stubGlobal('fetch', fetchMock);
    });

    afterEach(() => vi.unstubAllGlobals());

    const sent = (method: string): Uint8Array => {
        const [path, options] = fetchMock.mock.lastCall!;
        expect(path).toBe('/api/modules.pdump.controlplane.pdumpfb.v1.PdumpService/' + method);
        expect(options.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        return options.body;
    };

    const acceptUpdate = () => {
        const builder = new Builder();
        builder.finish(fb.SetConfigResponse.createSetConfigResponse(builder));
        fetchMock.mockResolvedValueOnce(reply(builder));
    };

    it.each([undefined, 0n, PDUMP_RATE_PPS_MAX])('preserves rate presence and the exact accepted value %s', async rate => {
        acceptUpdate();
        await pdumpApi.setConfig('capture', { rate_pps: rate });
        const request = decodeSetConfigRequest(sent('SetConfig'));
        expect(request.name()).toBe('capture');
        const config = request.config()!;
        expect(config.ratePps()).toBe(rate ?? null);
        expect(config.mode()).toBeNull();
        expect(config.snaplen()).toBeNull();
        expect(config.filter()).toBeNull();
        expect(config.ringName()).toBeNull();
    });

    it('sends explicit empty strings and zero mode without dropping them', async () => {
        acceptUpdate();
        await pdumpApi.setConfig('capture', { filter: '', mode: 0, snaplen: 256, ring_name: '' });
        const config = decodeSetConfigRequest(sent('SetConfig')).config()!;
        expect(config.filter()).toBe('');
        expect(config.mode()).toBe(0);
        expect(config.snaplen()).toBe(256);
        expect(config.ringName()).toBe('');
    });

    it.each([PDUMP_RATE_PPS_MAX + 1n, -1n, 2n ** 64n])('rejects invalid rate %s before a network request', async rate => {
        await expect(pdumpApi.setConfig('capture', { rate_pps: rate })).rejects.toThrow('Rate must be an integer');
        expect(fetchMock).not.toHaveBeenCalled();
    });

    it('rejects values that would wrap to valid scalar settings', async () => {
        for (const patch of [{ mode: 2 ** 32 }, { snaplen: -1 }, { mode: 0.5 }, { snaplen: NaN }]) {
            await expect(pdumpApi.setConfig('capture', patch)).rejects.toThrow(RangeError);
        }
        expect(fetchMock).not.toHaveBeenCalled();
    });

    it('lists, reads and deletes the named configuration', async () => {
        const builder = new Builder();
        const names = ['capture', '\uFEFFother'];
        const configs = fb.ListConfigsResponse.createConfigsVector(builder, names.map(name => builder.createString(name)));
        builder.finish(fb.ListConfigsResponse.createListConfigsResponse(builder, configs));
        fetchMock.mockResolvedValueOnce(reply(builder));
        expect(await pdumpApi.listConfigs()).toEqual({ configs: names });
        decodeListConfigsRequest(sent('ListConfigs'));

        fetchMock.mockResolvedValueOnce(capture('\uFEFFring'));
        expect(await pdumpApi.showConfig('capture')).toEqual({
            config: { filter: '', mode: 1, snaplen: 256, ring_name: '\uFEFFring', rate_pps: 0n },
        });
        expect(decodeShowConfigRequest(sent('ShowConfig')).name()).toBe('capture');

        const deleted = new Builder();
        deleted.finish(fb.DeleteConfigResponse.createDeleteConfigResponse(deleted));
        fetchMock.mockResolvedValueOnce(reply(deleted));
        await pdumpApi.deleteConfig('capture');
        expect(decodeDeleteConfigRequest(sent('DeleteConfig')).name()).toBe('capture');
    });

    it('rejects a truncated reply before exposing any settings', async () => {
        fetchMock.mockResolvedValueOnce(new Response(Uint8Array.of(1, 2, 3), {
            headers: { 'Content-Type': 'application/flatbuffers' },
        }));
        await expect(pdumpApi.showConfig('capture')).rejects.toThrow();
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
            .mockResolvedValueOnce(capture('r0'))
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
        expect(fetchMock.mock.calls[0][0]).toBe('/api/modules.pdump.controlplane.pdumpfb.v1.PdumpService/ShowConfig');
        expect(decodeShowConfigRequest(fetchMock.mock.calls[0][1].body).name()).toBe('demo');
        expect(fetchMock.mock.calls[0][1].signal).toBe(controller.signal);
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
