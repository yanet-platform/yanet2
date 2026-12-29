// @vitest-environment node
import { afterEach, describe, it, expect, vi } from 'vitest';
import { Builder } from 'flatbuffers';
import { DevicePipeline } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { decodeInspectRequest } from '@yanet/flatbuffers/inspect';
import { inspect, inventoryConfigNames, unionConfigNames } from './inspect';

describe('unionConfigNames', () => {
    it('regression: an empty service list plus a non-empty inventory yields the inventory names, so onDropped can fire after a restart', () => {
        expect(unionConfigNames([], ['acl0'])).toEqual(['acl0']);
    });

    it('keeps service names first, in their original order', () => {
        expect(unionConfigNames(['b', 'a'], [])).toEqual(['b', 'a']);
    });

    it('keeps service names before inventory-only names', () => {
        expect(unionConfigNames(['b'], ['a'])).toEqual(['b', 'a']);
    });

    it('lists a name present in both sources exactly once', () => {
        expect(unionConfigNames(['a', 'b'], ['a', 'b'])).toEqual(['a', 'b']);
    });

    it('returns the service list unchanged when the inventory is empty', () => {
        expect(unionConfigNames(['a', 'b'], [])).toEqual(['a', 'b']);
    });
});

const reply = (builder: Builder, instance: number): void => {
    builder.finish(fb.InspectResponse.createInspectResponse(builder, instance));
    respond(builder.asUint8Array());
};

const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Dataplane inspection', () => {
    it('sends an empty binary request and preserves 64-bit generations and weights', async () => {
        const builder = new Builder();
        const value = (1n << 64n) - 1n;
        const config = fb.CPConfigInfo.createCPConfigInfo(
            builder, builder.createString('acl'), builder.createString('acl0'), value,
        );
        const configs = fb.InstanceInfo.createCpConfigsVector(builder, [config]);
        const pipeline = DevicePipeline.createDevicePipeline(builder, builder.createString('p0'), value, false);
        const inputs = fb.DeviceInfo.createInputPipelinesVector(builder, [pipeline]);
        const device = fb.DeviceInfo.createDeviceInfo(builder, 0, builder.createString('eth0'), inputs, 0, 7);
        const devices = fb.InstanceInfo.createDevicesVector(builder, [device]);
        fb.InstanceInfo.startInstanceInfo(builder);
        fb.InstanceInfo.addCpConfigs(builder, configs);
        fb.InstanceInfo.addDevices(builder, devices);
        reply(builder, fb.InstanceInfo.endInstanceInfo(builder));

        const response = await inspect.inspect();
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/controlplane.ynfb.v1.InspectService/Inspect');
        expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        expect(decodeInspectRequest(options?.body as Uint8Array)).toBeInstanceOf(fb.InspectRequest);
        const instance = response.instanceInfo()!;
        expect(instance.cpConfigsLength()).toBe(1);
        const entry = instance.cpConfigs(0)!;
        expect(entry.type()).toBe('acl');
        expect(entry.name()).toBe('acl0');
        expect(entry.generation()).toBe(value);
        expect(instance.devicesLength()).toBe(1);
        const port = instance.devices(0)!;
        expect(port.index()).toBe(7);
        expect(port.name()).toBe('eth0');
        expect(port.outputPipelinesLength()).toBe(0);
        expect(port.inputPipelinesLength()).toBe(1);
        expect(port.inputPipelines(0)?.weight()).toBe(value);
    });

    it('rejects a truncated reply before exposing the inventory', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(inspect.inspect()).rejects.toThrow('Invalid FlatBuffers');
    });
});

describe('Shared-memory inventory', () => {
    it('keeps BOM-prefixed and space-padded names distinct in inventory order', async () => {
        const builder = new Builder();
        const acl = builder.createString('acl');
        const configs = fb.InstanceInfo.createCpConfigsVector(builder, [
            fb.CPConfigInfo.createCPConfigInfo(builder, acl, builder.createString('acl'), 0n),
            fb.CPConfigInfo.createCPConfigInfo(builder, acl, builder.createString('\uFEFFacl'), 0n),
            fb.CPConfigInfo.createCPConfigInfo(builder, acl, builder.createString(' acl '), 0n),
            fb.CPConfigInfo.createCPConfigInfo(builder, builder.createString('\uFEFFacl'), builder.createString('foreign'), 0n),
            fb.CPConfigInfo.createCPConfigInfo(builder, acl, builder.createString(''), 0n),
            fb.CPConfigInfo.createCPConfigInfo(builder, acl, 0, 0n),
        ]);
        fb.InstanceInfo.startInstanceInfo(builder);
        fb.InstanceInfo.addCpConfigs(builder, configs);
        reply(builder, fb.InstanceInfo.endInstanceInfo(builder));
        await expect(inventoryConfigNames('acl')).resolves.toEqual(['acl', '\uFEFFacl', ' acl ']);
    });

    it('returns an empty list when the instance is absent', async () => {
        reply(new Builder(), 0);
        await expect(inventoryConfigNames('acl')).resolves.toEqual([]);
    });

    it('returns an empty list when the configuration vector is absent', async () => {
        const builder = new Builder();
        fb.InstanceInfo.startInstanceInfo(builder);
        reply(builder, fb.InstanceInfo.endInstanceInfo(builder));
        await expect(inventoryConfigNames('acl')).resolves.toEqual([]);
    });
});
