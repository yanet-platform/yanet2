// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { decodeListDevicesRequest } from '@yanet/flatbuffers/device';
import { UpdateDevicePlainResponse } from '@yanet/flatbuffers/devices/plain/controlplane/plainfb/v1';
import { decodeUpdateDevicePlainRequest } from '@yanet/flatbuffers/plain';
import { ShowDeviceVlanResponse, UpdateDeviceVlanResponse } from '@yanet/flatbuffers/devices/vlan/controlplane/vlanfb/v1';
import { decodeShowDeviceVlanRequest, decodeUpdateDeviceVlanRequest } from '@yanet/flatbuffers/vlan';
import { GetDeviceVxlanResponse, UpdateDeviceVxlanResponse } from '@yanet/flatbuffers/devices/vxlan/controlplane/vxlanfb/v1';
import { decodeGetDeviceVxlanRequest, decodeUpdateDeviceVxlanRequest } from '@yanet/flatbuffers/vxlan';
import { decodeString } from './fb';
import { deviceIdentity, devices, packDevice } from './devices';

/** Serve one binary response at the HTTP boundary. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Device pipeline updates', () => {
    it('rejects a weighted or misplaced pre-selection binding', () => {
        const before = { name: 'decap', beforeSelection: true };
        expect(() => packDevice(new Builder(), { input: [{ ...before, weight: 1 }] })).toThrow(RangeError);
        expect(() => packDevice(new Builder(), { output: [{ name: 'out' }, before] })).toThrow(RangeError);
    });

    it.each(['', ' ', 'bad', '1e2', '1.00000000000000001', '18446744073709551615', -1, 0.5, 65536, NaN])(
        'rejects invalid weight %j before serialization',
        weight => expect(() => packDevice(new Builder(), { output: [{ name: 'out', weight }] })).toThrow(RangeError),
    );
});

describe('Plain device updates', () => {
    it('sends exact names and ordered 64-bit weights in both directions', async () => {
        const builder = new Builder();
        builder.finish(UpdateDevicePlainResponse.createUpdateDevicePlainResponse(builder));
        respond(builder.asUint8Array());
        await devices.updatePlain({
            name: '\uFEFFport',
            device: {
                input: [{ name: '\uFEFFin', weight: '65535' }, { name: 'off', weight: '0' }],
                output: [{ name: 'tag', beforeSelection: true }, { name: 'out', weight: '7' }],
            },
        });

        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/devices.plain.controlplane.plainfb.v1.DevicePlainService/UpdateDevice');
        expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        const request = decodeUpdateDevicePlainRequest(options?.body as Uint8Array);
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe('\uFEFFport');
        const device = request.device()!;
        expect(decodeString(device.input(0)!.name(Encoding.UTF8_BYTES))).toBe('\uFEFFin');
        expect(device.input(0)?.weight()).toBe(65535n);
        expect(device.input(1)?.weight()).toBe(0n);
        expect(device.input(1)?.beforeSelection()).toBe(false);
        expect(device.output(0)?.beforeSelection()).toBe(true);
        expect(device.output(0)?.weight()).toBe(0n);
        expect(device.output(1)?.name()).toBe('out');
        expect(device.output(1)?.weight()).toBe(7n);
    });

    it('sends empty bindings and rejects a truncated acknowledgement', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(devices.updatePlain({ name: 'port', device: {} })).rejects.toThrow('Invalid FlatBuffers');
        const [, options] = vi.mocked(fetch).mock.calls[0];
        const device = decodeUpdateDevicePlainRequest(options?.body as Uint8Array).device()!;
        expect(device.inputLength()).toBe(0);
        expect(device.outputLength()).toBe(0);
    });
});

describe('VLAN device bindings', () => {
    it('reads the VID and sends it with both pipeline directions', async () => {
        const builder = new Builder();
        ShowDeviceVlanResponse.startShowDeviceVlanResponse(builder);
        ShowDeviceVlanResponse.addVlan(builder, 4094);
        builder.finish(ShowDeviceVlanResponse.endShowDeviceVlanResponse(builder));
        respond(builder.asUint8Array());
        const response = await devices.showVlan('\uFEFFport');
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/devices.vlan.controlplane.vlanfb.v1.DeviceVlanService/ShowDevice');
        const read = decodeShowDeviceVlanRequest(options?.body as Uint8Array);
        expect(decodeString(read.name(Encoding.UTF8_BYTES))).toBe('\uFEFFport');

        builder.clear();
        builder.finish(UpdateDeviceVlanResponse.createUpdateDeviceVlanResponse(builder));
        respond(builder.asUint8Array());
        await devices.updateVlan({
            name: '\uFEFFport', vlan: response.vlan(),
            device: { input: [{ name: 'in', weight: '3' }], output: [{ name: 'out', weight: '0' }] },
        });
        const [updatePath, updateOptions] = vi.mocked(fetch).mock.calls[0];
        expect(updatePath).toBe('/api/devices.vlan.controlplane.vlanfb.v1.DeviceVlanService/UpdateDevice');
        const request = decodeUpdateDeviceVlanRequest(updateOptions?.body as Uint8Array);
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe('\uFEFFport');
        expect(request.vlan()).toBe(4094);
        expect(request.device()?.input(0)?.weight()).toBe(3n);
        expect(request.device()?.output(0)?.weight()).toBe(0n);
    });

    it.each([-1, 0.5, 4095, 65536, 2 ** 32, NaN])('rejects VID %j before serialization', async vlan => {
        await expect(devices.updateVlan({ name: 'port', vlan, device: {} })).rejects.toThrow(RangeError);
    });
});

describe('VXLAN tunnel settings', () => {
    const tunnel = {
        name: '\uFEFFtunnel',
        device: { input: [{ name: 'in', weight: '65535' }], output: [{ name: 'out', weight: '0' }] },
        vni: 0xFFFFFF, dstPort: 65535,
        srcMac: '02:00:00:00:00:01', dstMac: '02:00:00:00:00:02',
        srcIp: '10.0.0.1', dstIp: '10.0.0.2',
    };

    it('reads the exact tunnel name and preserves a zero VNI', async () => {
        const builder = new Builder();
        GetDeviceVxlanResponse.startGetDeviceVxlanResponse(builder);
        GetDeviceVxlanResponse.addDstPort(builder, 4789);
        builder.finish(GetDeviceVxlanResponse.endGetDeviceVxlanResponse(builder));
        respond(builder.asUint8Array());
        const response = await devices.getVxlan(tunnel.name);
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/devices.vxlan.controlplane.vxlanfb.v1.DeviceVxlanService/GetDevice');
        const read = decodeGetDeviceVxlanRequest(options?.body as Uint8Array);
        expect(decodeString(read.name(Encoding.UTF8_BYTES))).toBe(tunnel.name);
        expect(response.vni()).toBe(0);
        expect(response.dstPort()).toBe(4789);
    });

    it('sends both pipeline directions and the whole tunnel in one update', async () => {
        const builder = new Builder();
        builder.finish(UpdateDeviceVxlanResponse.createUpdateDeviceVxlanResponse(builder));
        respond(builder.asUint8Array());
        await devices.updateVxlan(tunnel);
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/devices.vxlan.controlplane.vxlanfb.v1.DeviceVxlanService/UpdateDevice');
        const request = decodeUpdateDeviceVxlanRequest(options?.body as Uint8Array);
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe(tunnel.name);
        expect(request.device()?.input(0)?.weight()).toBe(65535n);
        expect(request.device()?.output(0)?.weight()).toBe(0n);
        expect(request.vni()).toBe(tunnel.vni);
        expect(request.dstPort()).toBe(tunnel.dstPort);
        expect(request.srcMac()).toBe(tunnel.srcMac);
        expect(request.dstMac()).toBe(tunnel.dstMac);
        expect(request.srcIp()).toBe(tunnel.srcIp);
        expect(request.dstIp()).toBe(tunnel.dstIp);
    });

    it.each([{ vni: 2 ** 24 }, { vni: 0.5 }, { dstPort: 0 }, { dstPort: 65536 }, { dstPort: 2 ** 32 + 1 }])(
        'rejects invalid numbers before serialization %j',
        values => expect(devices.updateVxlan({ ...tunnel, ...values })).rejects.toThrow(RangeError),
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
