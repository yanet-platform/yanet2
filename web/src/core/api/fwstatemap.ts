import { createService, type CallOptions } from './client';

export interface MapStats {
    index_size?: number;
    extra_bucket_count?: number;
    max_chain_length?: number;
    layer_count?: number;
    total_elements?: number;
    max_deadline?: number;
    memory_used?: number;
    note?: string;
    stale_layer_count?: number;
}

export enum Direction {
    FORWARD = 0,
    BACKWARD = 1,
}

// The tables a map holds: one of an address family, or the lan and wan
// session tables of one stateful NAT64 instance.
export enum MapKind {
    V4 = 0,
    V6 = 1,
    NAT64 = 2,
}

export interface CreateMapRequest {
    name: string;
    kind: MapKind;
    // Sync stash buffer per worker in bytes; 0 or omitted selects room for 64
    // records.
    stash_size?: number;
}

export interface CreateMapResponse {}

export interface DeleteMapRequest {
    name: string;
}

export interface DeleteMapResponse {}

// ListMapsResponse lists every registered map by name, with each map's
// kind beside.
//
// A caller scopes a name to a kind without a per-map lookup: the two
// fields describe the same set of maps.
export interface ListMapsResponse {
    maps?: string[];
    kinds?: Record<string, MapKind>;
}

export interface FwStateKey {
    proto?: number;
    src_port?: number;
    dst_port?: number;
    // commonpb.IPAddress, serialized by the gateway as a bare IP string.
    src_addr?: string;
    dst_addr?: string;
}

export interface FwStateValue {
    external?: boolean;
    flags?: number;
    created_at?: number | string;
    updated_at?: number | string;
    packets_backward?: number | string;
    packets_forward?: number | string;
}

export interface FwStateEntry {
    key?: FwStateKey;
    value?: FwStateValue;
    idx?: number | string;
    expired?: boolean;
}

export interface ListEntriesRequest {
    map_name?: string;
    layer_index?: number;
    include_expired?: boolean;
    direction?: Direction;
    batch_size?: number;
    index?: number;
}

export interface ListEntriesResponse {
    entries?: FwStateEntry[];
    has_more?: boolean;
    index?: number | string;
    generation?: number | string;
}

export interface GetMapStatsRequest {
    name?: string;
}

// GetMapStatsResponse carries a map's statistics: of a nat64 map, stats
// describes its lan table and wan_stats its wan one.
//
// A map of one address family leaves wan_stats unset.
export interface GetMapStatsResponse {
    stats?: MapStats;
    wan_stats?: MapStats;
}

const fwStateMapService = createService('objects.fwstate.controlplane.fwstatemappb.v1.FWStateMapService');

export const fwstatemap = {
    getMapStats: (request: GetMapStatsRequest, options?: CallOptions): Promise<GetMapStatsResponse> =>
        fwStateMapService.callWithBody<GetMapStatsResponse>('GetMapStats', request, options),

    listMaps: (options?: CallOptions): Promise<ListMapsResponse> =>
        fwStateMapService.callWithBody<ListMapsResponse>('ListMaps', {}, options),

    // Only the name, the kind, and an optional stash size are sent:
    // leaving a sizing field at zero makes the service create the map with
    // its default dimensions.
    createMap: (request: CreateMapRequest, options?: CallOptions): Promise<CreateMapResponse> =>
        fwStateMapService.callWithBody<CreateMapResponse>(
            'CreateMap',
            { name: request.name, kind: request.kind, stash_size: request.stash_size },
            options,
        ),

    deleteMap: (request: DeleteMapRequest, options?: CallOptions): Promise<DeleteMapResponse> =>
        fwStateMapService.callWithBody<DeleteMapResponse>('DeleteMap', { name: request.name }, options),

    // One cursor batch: the response's index feeds the next request until
    // has_more is false.
    listEntriesPage: (
        request: ListEntriesRequest,
        options?: CallOptions,
    ): Promise<ListEntriesResponse> =>
        fwStateMapService.callWithBody<ListEntriesResponse>('ListEntries', request, options),
};
