// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
    decodeDeleteConfigRequest, decodeListConfigsRequest, decodeShowConfigRequest, decodeUpdateConfigRequest,
} from '@yanet/flatbuffers/fwstate';
import * as fb from '@yanet/flatbuffers/modules/fwstate/controlplane/fwstatefb/v1';
import { decodeString } from './fb';
import { formatSyncAddress, fwstate, type UpdateConfigRequest } from './fwstate';

const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

const sent = (method: string): Uint8Array => {
    const [path, options] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe('/api/modules.fwstate.controlplane.fwstatefb.v1.FWStateService/' + method);
    expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
    return options?.body as Uint8Array;
};

const update = async (request: UpdateConfigRequest) => {
    const builder = new Builder();
    builder.finish(fb.UpdateConfigResponse.createUpdateConfigResponse(builder));
    respond(builder.asUint8Array());
    await fwstate.updateConfig(request);
    return decodeUpdateConfigRequest(sent('UpdateConfig'));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Firewall state configurations', () => {
    it('targets the receiver independently of the local writer with the same name', async () => {
        const local = await update({ name: 'shared' });
        expect(local.receive()).toBe(false);
        const receiver = await update({
            name: 'shared', receive: true,
            sync_config: { listeners: [{ dst_addr: 'ff02::1', port: 9999 }] },
        });
        expect(receiver.receive()).toBe(true);
        respond(sent('UpdateConfig'));
        const snapshot = await fwstate.showConfig({ name: 'shared', receive: true });
        expect(decodeShowConfigRequest(sent('ShowConfig')).receive()).toBe(true);
        expect(snapshot.receive()).toBe(true);
        expect(snapshot.syncConfig()?.listenersLength()).toBe(1);
    });

    it('preserves omitted settings and distinguishes unlinking from keeping a link', async () => {
        const keep = await update({ name: 'fw', map_name_v4: '' });
        expect(keep.mapNameV4()).toBe('');
        expect(keep.mapNameV6()).toBeNull();
        expect(keep.syncConfig()).toBeNull();

        const clear = await update({ name: 'fw', map_name_v6: '', sync_config: { listeners: [] } });
        expect(clear.mapNameV4()).toBeNull();
        expect(clear.mapNameV6()).toBe('');
        const sync = clear.syncConfig()!;
        expect(sync.endpointsLength()).toBe(0);
        expect(sync.listenersLength()).toBe(0);
        expect(sync.syncMtu()).toBeNull();
        expect(sync.syncSuppressTimeout()).toBeNull();
    });

    it('keeps endpoint order, both halves of each IPv6 address and explicit zeroes', async () => {
        const request = await update({
            name: 'fw',
            map_name_v4: '\uFEFFmap',
            sync_config: {
                endpoints: [
                    { src_addr: '2001:db8:1:2:3:4:5:6', dst_addr: 'ff02::1', port: 1 },
                    { src_addr: '2001:db8::2', dst_addr: '2001:db8::3', port: 65535, mode: 'OUT', device: 'ring0 ' },
                ],
                listeners: [{ dst_addr: 'ff02::2', port: 1234 }],
                tcp_syn_ack: 100n, tcp_fin: 0n, tcp: 2n ** 48n - 1n, udp: 13n, default: 0n,
                sync_suppress_timeout: 0n, sync_mtu: 0,
            },
        });
        expect(request.name()).toBe('fw');
        expect(decodeString(request.mapNameV4(Encoding.UTF8_BYTES))).toBe('\uFEFFmap');
        const sync = request.syncConfig()!;
        expect(sync.endpointsLength()).toBe(2);
        expect(sync.endpointTargetsLength()).toBe(2);
        expect(sync.endpointTargets(0)!.mode()).toBe(fb.SyncMode.PIPELINE);
        expect(sync.endpointTargets(1)!.mode()).toBe(fb.SyncMode.OUT);
        expect(sync.endpointTargets(1)!.device()).toBe('ring0 ');
        expect(formatSyncAddress(sync.endpoints(0)!.srcAddr()!)).toBe('2001:db8:1:2:3:4:5:6');
        expect(formatSyncAddress(sync.endpoints(0)!.dstAddr()!)).toBe('ff02::1');
        expect(sync.endpoints(1)!.port()).toBe(65535);
        expect(formatSyncAddress(sync.listeners(0)!.dstAddr()!)).toBe('ff02::2');
        expect(sync.listeners(0)!.port()).toBe(1234);
        expect([sync.tcpSynAck(), sync.tcpSyn(), sync.tcpFin(), sync.tcp(), sync.udp(), sync.default_()])
            .toEqual([100n, null, 0n, 2n ** 48n - 1n, 13n, 0n]);
        expect(sync.syncSuppressTimeout()).toBe(0n);
        expect(sync.syncMtu()).toBe(0);

        // A complete reply and an update have the same layout.
        respond(sent('UpdateConfig'));
        const response = await fwstate.showConfig({ name: 'fw' });
        expect(decodeShowConfigRequest(sent('ShowConfig')).okIfNotFound()).toBe(false);
        expect(response.syncConfig()?.tcpFin()).toBe(0n);
        expect(decodeString(response.mapNameV4(Encoding.UTF8_BYTES))).toBe('\uFEFFmap');
    });

    it('allows an empty reply on a tolerated lookup miss', async () => {
        const builder = new Builder();
        fb.ShowConfigResponse.startShowConfigResponse(builder);
        builder.finish(fb.ShowConfigResponse.endShowConfigResponse(builder));
        respond(builder.asUint8Array());
        const response = await fwstate.showConfig({ name: 'missing', ok_if_not_found: true });
        const request = decodeShowConfigRequest(sent('ShowConfig'));
        expect(request.name()).toBe('missing');
        expect(request.okIfNotFound()).toBe(true);
        expect(response.name()).toBeNull();
        expect(response.syncConfig()).toBeNull();
    });

    it('lists and deletes configurations without stripping the initial byte order mark', async () => {
        const names = ['\uFEFFfw', 'other'];
        const builder = new Builder();
        const configs = fb.ListConfigsResponse.createConfigsVector(builder, names.map(name => builder.createString(name)));
        builder.finish(fb.ListConfigsResponse.createListConfigsResponse(builder, configs));
        respond(builder.asUint8Array());
        expect(await fwstate.listConfigs()).toEqual(names);
        decodeListConfigsRequest(sent('ListConfigs'));

        const reply = new Builder();
        reply.finish(fb.DeleteConfigResponse.createDeleteConfigResponse(reply));
        respond(reply.asUint8Array());
        await fwstate.deleteConfig({ name: names[0] });
        expect(decodeString(decodeDeleteConfigRequest(sent('DeleteConfig')).name(Encoding.UTF8_BYTES))).toBe(names[0]);
    });

    it('refuses invalid addresses and integer overflow before sending a request', async () => {
        vi.stubGlobal('fetch', vi.fn());
        for (const sync_config of [
            { listeners: [{ dst_addr: '192.0.2.1', port: 1234 }] },
            { listeners: [{ dst_addr: 'ff02::1', port: 2 ** 32 }] },
            { tcp: 2n ** 64n }, { default: -1n }, { sync_mtu: 2 ** 32 },
        ]) {
            await expect(fwstate.updateConfig({ name: 'fw', sync_config })).rejects.toThrow(RangeError);
        }
        expect(fetch).not.toHaveBeenCalled();
    });

    it('rejects a truncated reply before exposing the config', async () => {
        respond(Uint8Array.of(1, 2, 3));
        await expect(fwstate.showConfig({ name: 'fw' })).rejects.toThrow();
    });
});
