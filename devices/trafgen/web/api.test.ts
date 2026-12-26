// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/devices/trafgen/controlplane/trafgenfb/v1';
import { decodeSetRateRequest, decodeUploadPcapRequest } from '@yanet/flatbuffers/trafgen';
import { trafgen } from './api';

const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Trafgen', () => {
    it.each([0n, 9007199254740993n, 18446744073709551615n])('preserves rate %s across a write and read', async rate => {
        const ack = new Builder();
        ack.finish(fb.SetRateResponse.createSetRateResponse(ack));
        respond(ack.asUint8Array());
        await trafgen.setRate('gen0', rate);
        const [, options] = vi.mocked(fetch).mock.calls[0];
        expect(decodeSetRateRequest(options?.body as Uint8Array).ratePps()).toBe(rate);

        const reply = new Builder();
        reply.finish(fb.ShowConfigResponse.createShowConfigResponse(reply, rate, 0, 0n));
        respond(reply.asUint8Array());
        expect((await trafgen.showConfig('gen0')).ratePps()).toBe(rate);
    });

    it.each([-1n, 1n << 64n])('rejects rate %s before it wraps', async rate => {
        await expect(trafgen.setRate('gen0', rate)).rejects.toThrow(RangeError);
    });

    it('sends the original capture bytes and UTF-8 device name', async () => {
        const ack = new Builder();
        ack.finish(fb.UploadPcapResponse.createUploadPcapResponse(ack));
        respond(ack.asUint8Array());
        const bytes = new Uint8Array([0xd4, 0xc3, 0xb2, 0xa1, 0, 0xff]);
        await trafgen.uploadPcap('генератор', bytes);
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/devices.trafgen.controlplane.trafgenfb.v1.TrafgenService/UploadPcap');
        const request = decodeUploadPcapRequest(options?.body as Uint8Array);
        expect(request.name()).toBe('генератор');
        expect(request.pcapArray()).toEqual(bytes);
    });
});
