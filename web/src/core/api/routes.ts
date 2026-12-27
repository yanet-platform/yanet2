import { Builder, Encoding, type Offset } from 'flatbuffers';
import { IPRange, MACAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/modules/route/controlplane/routefb/v1';
import * as rib from '@yanet/flatbuffers/operators/route/operatorfb/v1';
import { RouteService as RIBService } from '@yanet/flatbuffers/rib';
import { RouteService } from '@yanet/flatbuffers/route';
import {
    ipAddressToString, ipPrefixToString, macAddressToString, parseMACAddress, writeIPAddress, writeIPPrefix,
} from './address';
import { call, decodeString } from './fb';
import type { CallOptions } from './client';
import type { IPRangeWire } from '../utils/netip';

// Route types

export const RouteSourceID = {
    UNKNOWN: rib.RouteSourceID.ROUTE_SOURCE_ID_UNKNOWN,
    STATIC: rib.RouteSourceID.ROUTE_SOURCE_ID_STATIC,
    BIRD: rib.RouteSourceID.ROUTE_SOURCE_ID_BIRD,
} as const;
export type RouteSourceID = rib.RouteSourceID;

export interface LargeCommunity {
    global_administrator?: number;
    local_data_part1?: number;
    local_data_part2?: number;
}

export interface Route {
    prefix?: string;
    next_hop?: string;
    peer?: string;
    route_distinguisher?: bigint;
    peer_as?: number;
    origin_as?: number;
    med?: number;
    pref?: number;
    as_path_len?: number;
    source?: RouteSourceID;
    large_communities?: LargeCommunity[];
    is_best?: boolean;
    global_id?: number;
    ifindex?: number;
    mpls_label_stack?: number[];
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
    prefix?: string;
    nexthop_addrs?: string[];
    do_flush?: boolean;
    source_id?: RouteSourceID;
}

export interface InsertRouteResponse {
}

export interface DeleteRouteRequest {
    name?: string;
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

const readRoutes = (response: rib.ShowRoutesResponse | rib.LookupRouteResponse): Route[] =>
    Array.from({ length: response.routesLength() }, (_, idx) => {
        const entry = response.routes(idx)!;
        const prefix = entry.prefix();
        const hop = entry.nextHop();
        const peer = entry.peer();
        const labels = entry.mplsLabelStackArray();
        return {
            prefix: prefix ? ipPrefixToString(prefix) : undefined,
            next_hop: hop ? ipAddressToString(hop) : undefined,
            peer: peer ? ipAddressToString(peer) : undefined,
            route_distinguisher: entry.routeDistinguisher(),
            peer_as: entry.peerAs(),
            origin_as: entry.originAs(),
            med: entry.med(),
            pref: entry.pref(),
            as_path_len: entry.asPathLen(),
            source: entry.source(),
            large_communities: Array.from({ length: entry.largeCommunitiesLength() }, (_, member) => {
                const community = entry.largeCommunities(member)!;
                return {
                    global_administrator: community.globalAdministrator(),
                    local_data_part1: community.localDataPart1(),
                    local_data_part2: community.localDataPart2(),
                };
            }),
            is_best: entry.isBest(),
            global_id: entry.globalId(),
            ifindex: entry.ifindex(),
            mpls_label_stack: labels ? Array.from(labels) : undefined,
        };
    });

export interface LookupRouteRequest {
    name?: string;
    ip_addr?: string;
}

export interface LookupRouteResponse {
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
    showRoutes: async (request: ShowRoutesRequest, options?: CallOptions): Promise<ShowRoutesResponse> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        builder.finish(rib.ShowRoutesRequest.createShowRoutesRequest(builder, name,
            request.ipv4_only ?? false, request.ipv6_only ?? false));
        const response = await call(RIBService.ShowRoutes, builder.asUint8Array(), options);
        return { routes: readRoutes(response) };
    },
    insertRoute: async (request: InsertRouteRequest, options?: CallOptions): Promise<InsertRouteResponse> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        const prefix = writeIPPrefix(builder, request.prefix ?? '');
        const hops = rib.InsertRouteRequest.createNexthopAddrsVector(builder,
            (request.nexthop_addrs ?? []).map(hop => writeIPAddress(builder, hop)));
        rib.InsertRouteRequest.startInsertRouteRequest(builder);
        rib.InsertRouteRequest.addName(builder, name);
        rib.InsertRouteRequest.addPrefix(builder, prefix);
        rib.InsertRouteRequest.addNexthopAddrs(builder, hops);
        rib.InsertRouteRequest.addDoFlush(builder, request.do_flush ?? false);
        rib.InsertRouteRequest.addSourceId(builder, request.source_id ?? RouteSourceID.UNKNOWN);
        builder.finish(rib.InsertRouteRequest.endInsertRouteRequest(builder));
        await call(RIBService.InsertRoute, builder.asUint8Array(), options);
        return {};
    },
    deleteRoute: async (request: DeleteRouteRequest, options?: CallOptions): Promise<DeleteRouteResponse> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        const prefix = writeIPPrefix(builder, request.prefix ?? '');
        const hops = rib.DeleteRouteRequest.createNexthopAddrsVector(builder,
            (request.nexthop_addrs ?? []).map(hop => writeIPAddress(builder, hop)));
        rib.DeleteRouteRequest.startDeleteRouteRequest(builder);
        rib.DeleteRouteRequest.addName(builder, name);
        rib.DeleteRouteRequest.addPrefix(builder, prefix);
        rib.DeleteRouteRequest.addNexthopAddrs(builder, hops);
        rib.DeleteRouteRequest.addDoFlush(builder, request.do_flush ?? false);
        rib.DeleteRouteRequest.addSourceId(builder, request.source_id ?? RouteSourceID.UNKNOWN);
        builder.finish(rib.DeleteRouteRequest.endDeleteRouteRequest(builder));
        await call(RIBService.DeleteRoute, builder.asUint8Array(), options);
        return {};
    },
    flushRoutes: async (request: FlushRoutesRequest, options?: CallOptions): Promise<FlushRoutesResponse> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        builder.finish(rib.FlushRoutesRequest.createFlushRoutesRequest(builder, name));
        await call(RIBService.FlushRoutes, builder.asUint8Array(), options);
        return {};
    },
    lookupRoute: async (request: LookupRouteRequest, options?: CallOptions): Promise<LookupRouteResponse> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        const address = writeIPAddress(builder, request.ip_addr ?? '');
        rib.LookupRouteRequest.startLookupRouteRequest(builder);
        rib.LookupRouteRequest.addName(builder, name);
        rib.LookupRouteRequest.addIpAddr(builder, address);
        builder.finish(rib.LookupRouteRequest.endLookupRouteRequest(builder));
        const response = await call(RIBService.LookupRoute, builder.asUint8Array(), options);
        const prefix = response.prefix();
        return { prefix: prefix ? ipPrefixToString(prefix) : undefined, routes: readRoutes(response) };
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
    listConfigs: async (options?: CallOptions): Promise<ListConfigsResponse> => {
        const builder = new Builder();
        builder.finish(rib.ListConfigsRequest.createListConfigsRequest(builder));
        const response = await call(RIBService.ListConfigs, builder.asUint8Array(), options);
        const configs = Array.from({ length: response.configsLength() }, (_, idx) =>
            decodeString(response.configs(idx, Encoding.UTF8_BYTES)));
        return { configs };
    },
};

export interface UpdateFIBRequest {
    module_name?: string;
    entries?: FIBEntry[];
    hosts?: FIBHost[];
}
