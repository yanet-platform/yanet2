import { createService, type CallOptions } from './client';
import type { MACAddress } from './neighbours';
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
    entries?: FIBEntry[];
    hosts?: FIBHost[];
}

export interface FIBNexthop {
    dst_mac?: MACAddress;
    src_mac?: MACAddress;
    device?: string;
    /** Explicit nexthop counter name. Empty lets the server generate one. */
    counter?: string;
}

const routeService = createService('modules.route.controlplane.routepb.v1.RouteService');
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
    listConfigs: (options?: CallOptions): Promise<ListConfigsResponse> => {
        return routeService.call<ListConfigsResponse>('ListConfigs', options);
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
    showFIB: (request: ShowFIBRequest, options?: CallOptions): Promise<ShowFIBResponse> => {
        return routeService.callWithBody<ShowFIBResponse>('ShowFIB', request, options);
    },
    updateFIB: (request: UpdateFIBRequest, options?: CallOptions): Promise<UpdateFIBResponse> => {
        return routeService.callWithBody<UpdateFIBResponse>('UpdateFIB', request, options);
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

export interface UpdateFIBResponse {}
