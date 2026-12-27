import { Builder, Encoding, type Offset } from 'flatbuffers';
import { IPRange, MACAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/modules/route/controlplane/routefb/v1';
import { RouteService } from '@yanet/flatbuffers/route';
import { ipAddressToString, macAddressToString, parseMACAddress, writeIPAddress } from './address';
import { call, decodeString } from './fb';
import { createService, type CallOptions } from './client';
import type { IPRangeWire } from '../utils/netip';

// Route types

export enum RouteSourceID {
    UNKNOWN = 0,
    STATIC = 1,
    BIRD = 2,
}

export interface LargeCommunity {
    global_administrator?: number;
    local_data_part1?: number;
    local_data_part2?: number;
}

export interface Route {
    // commonpb.IPPrefix, serialized by the gateway as a bare CIDR string.
    prefix?: string;
    // commonpb.IPAddress, serialized by the gateway as a bare IP string.
    next_hop?: string;
    peer?: string;
    route_distinguisher?: string | number; // uint64
    peer_as?: number;
    origin_as?: number;
    med?: number;
    pref?: number;
    as_path_len?: number;
    source?: number; // RouteSourceID enum
    large_communities?: LargeCommunity[];
    is_best?: boolean;
}

import type { ListConfigsResponse } from './shared';
export type { ListConfigsResponse };

export interface ShowRoutesRequest {
    name?: string;
    ipv4_only?: boolean;
    ipv6_only?: boolean;
}

export interface ShowRoutesResponse {
    routes?: Route[];
}

export interface InsertRouteRequest {
    name?: string;
    // commonpb.IPPrefix, serialized by the gateway as a bare CIDR string.
    prefix?: string;
    nexthop_addrs?: string[];
    do_flush?: boolean;
    source_id?: RouteSourceID;
}

export interface InsertRouteResponse {
}

export interface DeleteRouteRequest {
    name?: string;
    // commonpb.IPPrefix, serialized by the gateway as a bare CIDR string.
    prefix?: string;
    nexthop_addrs?: string[];
    do_flush?: boolean;
    source_id?: RouteSourceID;
}

export interface DeleteRouteResponse {
}

export interface FlushRoutesRequest {
    name?: string;
}

export interface FlushRoutesResponse {
}

// FIB types

export interface ShowFIBRequest {
    name?: string;
    ipv4_only?: boolean;
    ipv6_only?: boolean;
}

export interface FIBEntry {
    range?: IPRangeWire;
    nexthops?: FIBNexthop[];
}

/** A directly connected host, looked up before every entry. */
export interface FIBHost {
    address?: string;
    nexthop?: FIBNexthop;
}

export interface ShowFIBResponse {
    entries: Iterable<FIBEntry>;
    hosts?: FIBHost[];
}

export interface FIBNexthop {
    dst_mac?: string;
    src_mac?: string;
    device?: string;
    /** Explicit nexthop counter name. Empty lets the server generate one. */
    counter?: string;
}

const readNexthop = (hop: fb.FIBNexthop): FIBNexthop => {
    const source = hop.srcMac();
    const destination = hop.dstMac();
    if (!source || !destination) throw new Error('Missing FIB MAC address');
    return {
        dst_mac: macAddressToString(destination),
        src_mac: macAddressToString(source),
        device: decodeString(hop.device(Encoding.UTF8_BYTES)),
        counter: decodeString(hop.counter(Encoding.UTF8_BYTES)),
    };
};

/** The editor flattens each range immediately, keeping only editable rows. */
function* readEntries(response: fb.ShowFIBResponse): Iterable<FIBEntry> {
    for (let idx = 0; idx < response.entriesLength(); idx++) {
        const entry = response.entries(idx)!;
        const range = entry.range();
        const start = range?.start();
        const end = range?.end();
        if (!start || !end) throw new Error('Incomplete FIB range');
        yield {
            range: { start: ipAddressToString(start), end: ipAddressToString(end) },
            nexthops: Array.from({ length: entry.nexthopsLength() }, (_, member) =>
                readNexthop(entry.nexthops(member)!)),
        };
    }
}

const writeNexthop = (builder: Builder, hop: FIBNexthop): Offset => {
    const device = builder.createString(hop.device ?? '');
    const counter = hop.counter ? builder.createString(hop.counter) : 0;
    const source = parseMACAddress(hop.src_mac ?? '');
    const destination = parseMACAddress(hop.dst_mac ?? '');
    fb.FIBNexthop.startFIBNexthop(builder);
    fb.FIBNexthop.addDstMac(builder, MACAddress.createMACAddress(builder, destination));
    fb.FIBNexthop.addSrcMac(builder, MACAddress.createMACAddress(builder, source));
    fb.FIBNexthop.addDevice(builder, device);
    fb.FIBNexthop.addCounter(builder, counter);
    return fb.FIBNexthop.endFIBNexthop(builder);
};

const writeEntry = (builder: Builder, entry: FIBEntry): Offset => {
    const start = writeIPAddress(builder, entry.range?.start ?? '');
    const end = writeIPAddress(builder, entry.range?.end ?? '');
    IPRange.startIPRange(builder);
    IPRange.addStart(builder, start);
    IPRange.addEnd(builder, end);
    const range = IPRange.endIPRange(builder);
    const hops = (entry.nexthops ?? []).map(hop => writeNexthop(builder, hop));
    return fb.FIBEntry.createFIBEntry(builder, range, fb.FIBEntry.createNexthopsVector(builder, hops));
};

const writeHost = (builder: Builder, host: FIBHost): Offset => {
    if (!host.nexthop) throw new Error('Missing host nexthop');
    const address = writeIPAddress(builder, host.address ?? '');
    const hop = writeNexthop(builder, host.nexthop);
    fb.FIBHost.startFIBHost(builder);
    fb.FIBHost.addAddress(builder, address);
    fb.FIBHost.addNexthop(builder, hop);
    return fb.FIBHost.endFIBHost(builder);
};

const operatorRouteService = createService('operators.route.operatorpb.v1.RouteService');

export interface LookupRouteRequest {
    name?: string;
    ip_addr?: string;
}

export interface LookupRouteResponse {
    // commonpb.IPPrefix, serialized by the gateway as a bare CIDR string.
    prefix?: string;
    routes?: Route[];
}

export const route = {
    listConfigs: async (options?: CallOptions): Promise<ListConfigsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListConfigsRequest.createListConfigsRequest(builder));
        const response = await call(RouteService.ListConfigs, builder.asUint8Array(), options);
        const configs = Array.from({ length: response.configsLength() }, (_, idx) =>
            decodeString(response.configs(idx, Encoding.UTF8_BYTES)));
        return { configs };
    },
    showRoutes: (request: ShowRoutesRequest, options?: CallOptions): Promise<ShowRoutesResponse> => {
        return operatorRouteService.callWithBody<ShowRoutesResponse>('ShowRoutes', request, options);
    },
    insertRoute: (request: InsertRouteRequest, options?: CallOptions): Promise<InsertRouteResponse> => {
        return operatorRouteService.callWithBody<InsertRouteResponse>('InsertRoute', request, options);
    },
    deleteRoute: (request: DeleteRouteRequest, options?: CallOptions): Promise<DeleteRouteResponse> => {
        return operatorRouteService.callWithBody<DeleteRouteResponse>('DeleteRoute', request, options);
    },
    flushRoutes: (request: FlushRoutesRequest, options?: CallOptions): Promise<FlushRoutesResponse> => {
        return operatorRouteService.callWithBody<FlushRoutesResponse>('FlushRoutes', request, options);
    },
    lookupRoute: (request: LookupRouteRequest, options?: CallOptions): Promise<LookupRouteResponse> => {
        return operatorRouteService.callWithBody<LookupRouteResponse>('LookupRoute', request, options);
    },
    showFIB: async (request: ShowFIBRequest, options?: CallOptions): Promise<ShowFIBResponse> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        builder.finish(fb.ShowFIBRequest.createShowFIBRequest(builder, name,
            request.ipv4_only ?? false, request.ipv6_only ?? false));
        const response = await call(RouteService.ShowFIB, builder.asUint8Array(), options);
        const hosts = Array.from({ length: response.hostsLength() }, (_, idx) => {
            const host = response.hosts(idx)!;
            const address = host.address();
            const hop = host.nexthop();
            if (!address || !hop) throw new Error('Incomplete FIB host');
            return { address: ipAddressToString(address), nexthop: readNexthop(hop) };
        });
        return { entries: readEntries(response), hosts };
    },
    updateFIB: async (request: UpdateFIBRequest, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        const name = builder.createString(request.module_name ?? '');
        const entries = fb.UpdateFIBRequest.createEntriesVector(builder,
            (request.entries ?? []).map(entry => writeEntry(builder, entry)));
        const hosts = fb.UpdateFIBRequest.createHostsVector(builder,
            (request.hosts ?? []).map(host => writeHost(builder, host)));
        builder.finish(fb.UpdateFIBRequest.createUpdateFIBRequest(builder, name, entries, hosts));
        await call(RouteService.UpdateFIB, builder.asUint8Array(), options);
    },
};

export const routeOperator = {
    listConfigs: (options?: CallOptions): Promise<ListConfigsResponse> => {
        return operatorRouteService.call<ListConfigsResponse>('ListConfigs', options);
    },
};

export interface UpdateFIBRequest {
    module_name?: string;
    entries?: FIBEntry[];
    hosts?: FIBHost[];
}
