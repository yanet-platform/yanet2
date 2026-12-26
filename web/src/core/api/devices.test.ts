// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { decodeListDevicesRequest } from '@yanet/flatbuffers/device';
import { deviceIdentity, devices, toDevicePayload } from './devices';

/** Serve one binary response at the HTTP boundary. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Device pipeline updates', () => {
    it('sends numeric weights in both directions and keeps omitted weights absent', () => {
        const payload = toDevicePayload(
            [{ name: 'disabled', weight: '0' }, { name: 'in', weight: '65535' }],
            [{ name: 'out', weight: 1 }, { name: 'idle' }],
        );
        expect(payload).toStrictEqual({
            input: [{ name: 'disabled', weight: 0 }, { name: 'in', weight: 65535 }],
            output: [{ name: 'out', weight: 1 }, { name: 'idle' }],
        });
    });

    it.each(['', ' ', 'bad', '1e2', '1.00000000000000001', '18446744073709551615', -1, 0.5, 65536, NaN])(
        'rejects invalid weight %j before serialization',
        weight => expect(() => toDevicePayload([], [{ name: 'out', weight }])).toThrow(RangeError),
    );
});

describe('Device registry', () => {
    it('preserves registry indices and distinguishes names and types with a leading U+FEFF', async () => {
        const builder = new Builder();
        const ids = fb.ListDevicesResponse.createIdsVector(builder, [
            fb.DeviceId.createDeviceId(builder, builder.createString('plain'), builder.createString('port'), 0),
            fb.DeviceId.createDeviceId(builder, builder.createString('\uFEFFplain'), builder.createString('\uFEFFport'), 9),
        ]);
        builder.finish(fb.ListDevicesResponse.createListDevicesResponse(builder, ids));
        respond(builder.asUint8Array());

        const listing = await devices.list();
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/controlplane.ynfb.v1.DeviceService/List');
        expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        expect(decodeListDevicesRequest(options?.body as Uint8Array)).toBeInstanceOf(fb.ListDevicesRequest);
        expect(listing.idsLength()).toBe(2);
        expect(deviceIdentity(listing.ids(0)!)).toEqual({ type: 'plain', name: 'port' });
        expect(deviceIdentity(listing.ids(1)!)).toEqual({ type: '\uFEFFplain', name: '\uFEFFport' });
        expect(listing.ids(1)?.index()).toBe(9);
    });

    it('rejects a truncated reply before exposing the registry', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(devices.list()).rejects.toThrow('Invalid FlatBuffers');
    });
});
