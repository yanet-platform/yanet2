import { Builder, Encoding, type Offset } from 'flatbuffers';
import type { IPv6Address as WireAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import { FWStateService } from '@yanet/flatbuffers/fwstate';
import * as fb from '@yanet/flatbuffers/modules/fwstate/controlplane/fwstatefb/v1';
import { bigIntToBytes, formatIPFromBytes, IPv6Address } from '../utils/netip';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';
import { vector } from './filterWire';

interface SyncConfig {
    // Supplying sync_config replaces both lists, even if either is omitted.
    endpoints?: { src_addr: string; dst_addr: string; port: number; mode?: 'PIPELINE' | 'IN' | 'OUT'; device?: string }[];
    listeners?: { dst_addr: string; port: number }[];
    tcp_syn_ack?: bigint;
    tcp_syn?: bigint;
    tcp_fin?: bigint;
    tcp?: bigint;
    udp?: bigint;
    default?: bigint;
    sync_suppress_timeout?: bigint;
    sync_mtu?: number;
}

export interface UpdateConfigRequest {
    receive?: boolean;
    name: string;
    map_name_v4?: string;
    map_name_v6?: string;
    sync_config?: SyncConfig;
}

export const formatSyncAddress = (address: WireAddress): string =>
    formatIPFromBytes(bigIntToBytes((address.hi() << 64n) | address.lo(), 16));

const parseAddress = (text: string): bigint => {
    const address = IPv6Address.parse(text);
    if (!address.ok) throw new RangeError('Invalid IPv6 address ' + text);
    return address.value.toBigInt();
};

const uint32 = (value: number): number => {
    if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) throw new RangeError('Invalid port or MTU');
    return value;
};

const timeout = (value?: bigint): bigint | null => {
    if (value === undefined) return null;
    if (BigInt.asUintN(64, value) !== value) throw new RangeError('Invalid sync timeout');
    return value;
};

const writeSyncConfig = (builder: Builder, sync: SyncConfig): Offset => {
    const endpoints = vector(builder, sync.endpoints, fb.SyncConfig.startEndpointsVector, endpoint => {
        const src = parseAddress(endpoint.src_addr);
        const dst = parseAddress(endpoint.dst_addr);
        fb.SyncEndpoint.createSyncEndpoint(builder, src >> 64n, BigInt.asUintN(64, src),
            dst >> 64n, BigInt.asUintN(64, dst), uint32(endpoint.port));
    });
    const listeners = vector(builder, sync.listeners, fb.SyncConfig.startListenersVector, listener => {
        const dst = parseAddress(listener.dst_addr);
        fb.SyncListenEndpoint.createSyncListenEndpoint(builder, dst >> 64n, BigInt.asUintN(64, dst), uint32(listener.port));
    });
    const targets = sync.endpoints?.some(e => e.mode && e.mode !== 'PIPELINE')
        ? fb.SyncConfig.createEndpointTargetsVector(builder, sync.endpoints.map(e =>
            fb.SyncTarget.createSyncTarget(builder, e.device ? builder.createString(e.device) : 0, fb.SyncMode[e.mode ?? 'PIPELINE'])))
        : 0;
    return fb.SyncConfig.createSyncConfig(builder, endpoints, listeners,
        timeout(sync.tcp_syn_ack), timeout(sync.tcp_syn), timeout(sync.tcp_fin), timeout(sync.tcp),
        timeout(sync.udp), timeout(sync.default), timeout(sync.sync_suppress_timeout),
        sync.sync_mtu === undefined ? null : uint32(sync.sync_mtu), targets);
};

export const fwstate = {
    listConfigs: async (options?: CallOptions, receive = false): Promise<string[]> => {
        const builder = new Builder();
        builder.finish(fb.ListConfigsRequest.createListConfigsRequest(builder, receive));
        const response = await call(FWStateService.ListConfigs, builder.asUint8Array(), options);
        return Array.from({ length: response.configsLength() }, (_, idx) =>
            decodeString(response.configs(idx, Encoding.UTF8_BYTES)));
    },

    showConfig: async (request: { name: string; receive?: boolean; ok_if_not_found?: boolean }, options?: CallOptions) => {
        const builder = new Builder();
        builder.finish(fb.ShowConfigRequest.createShowConfigRequest(builder,
            builder.createString(request.name), request.ok_if_not_found ?? false, request.receive ?? false));
        return call(FWStateService.ShowConfig, builder.asUint8Array(), options);
    },

    updateConfig: async (request: UpdateConfigRequest, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        const name = builder.createString(request.name);
        // An omitted link stays untouched. An explicit empty string unlinks it.
        const v4 = request.map_name_v4 === undefined ? 0 : builder.createString(request.map_name_v4);
        const v6 = request.map_name_v6 === undefined ? 0 : builder.createString(request.map_name_v6);
        const sync = request.sync_config ? writeSyncConfig(builder, request.sync_config) : 0;
        fb.UpdateConfigRequest.startUpdateConfigRequest(builder);
        fb.UpdateConfigRequest.addReceive(builder, request.receive ?? false);
        fb.UpdateConfigRequest.addName(builder, name);
        fb.UpdateConfigRequest.addMapNameV4(builder, v4);
        fb.UpdateConfigRequest.addMapNameV6(builder, v6);
        fb.UpdateConfigRequest.addSyncConfig(builder, sync);
        builder.finish(fb.UpdateConfigRequest.endUpdateConfigRequest(builder));
        await call(FWStateService.UpdateConfig, builder.asUint8Array(), options);
    },

    deleteConfig: async ({ name, receive = false }: { name: string; receive?: boolean }, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.DeleteConfigRequest.createDeleteConfigRequest(builder, builder.createString(name), receive));
        await call(FWStateService.DeleteConfig, builder.asUint8Array(), options);
    },
};
