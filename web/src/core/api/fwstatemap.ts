import { Builder, Encoding } from 'flatbuffers';
import { FWStateMapService } from '@yanet/flatbuffers/fwstatemap';
import * as fb from '@yanet/flatbuffers/objects/fwstate/controlplane/fwstatemapfb/v1';
import { formatIPFromBytes } from '../utils/netip';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';

export { Direction, Kind as MapKind, type FwStateEntry, type MapStats } from '@yanet/flatbuffers/objects/fwstate/controlplane/fwstatemapfb/v1';

/** Keep the dotted IPv4 tail of mapped IPv6 addresses in state listings. */
export const formatStateAddress = (bytes?: Uint8Array | null): string => {
    if (!bytes) return '';
    if (bytes.length === 16 && bytes[10] === 0xff && bytes[11] === 0xff &&
        bytes.subarray(0, 10).every(byte => byte === 0)) {
        return '::ffff:' + formatIPFromBytes(bytes.subarray(12));
    }
    return formatIPFromBytes(bytes);
};

export interface ListEntriesRequest {
    map_name: string;
    layer_index: number;
    include_expired: boolean;
    direction: fb.Direction;
    batch_size: number;
    index: bigint;
}

export const fwstatemap = {
    getMapStats: async ({ name }: { name: string }, options?: CallOptions) => {
        const builder = new Builder();
        builder.finish(fb.GetMapStatsRequest.createGetMapStatsRequest(builder, builder.createString(name)));
        return call(FWStateMapService.GetMapStats, builder.asUint8Array(), options);
    },

    listMaps: async (options?: CallOptions): Promise<Map<string, fb.Kind>> => {
        const builder = new Builder();
        builder.finish(fb.ListMapsRequest.createListMapsRequest(builder));
        const response = await call(FWStateMapService.ListMaps, builder.asUint8Array(), options);
        if (response.mapsLength() !== response.kindsLength()) {
            throw new Error('FWState map names and kinds have different lengths');
        }
        const maps = new Map<string, fb.Kind>();
        for (let idx = 0; idx < response.mapsLength(); idx++) {
            maps.set(decodeString(response.maps(idx, Encoding.UTF8_BYTES)), response.kinds(idx)!);
        }
        return maps;
    },

    createMap: async (
        request: { name: string; kind: fb.Kind; stash_size?: bigint },
        options?: CallOptions,
    ): Promise<void> => {
        const { name, kind, stash_size: stashSize = 0n } = request;
        if (kind !== fb.Kind.V4 && kind !== fb.Kind.V6 && kind !== fb.Kind.NAT64) {
            throw new RangeError('Invalid map kind');
        }
        if (BigInt.asUintN(64, stashSize) !== stashSize) throw new RangeError('Invalid stash size');
        const builder = new Builder();
        builder.finish(fb.CreateMapRequest.createCreateMapRequest(builder, builder.createString(name),
            kind, 0, 0, 0, stashSize));
        await call(FWStateMapService.CreateMap, builder.asUint8Array(), options);
    },

    deleteMap: async ({ name }: { name: string }, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.DeleteMapRequest.createDeleteMapRequest(builder, builder.createString(name)));
        await call(FWStateMapService.DeleteMap, builder.asUint8Array(), options);
    },

    listEntriesPage: async (request: ListEntriesRequest, options?: CallOptions) => {
        const { map_name, layer_index, include_expired, direction, batch_size, index } = request;
        for (const value of [layer_index, batch_size]) {
            if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) throw new RangeError('Invalid map dimension');
        }
        if (direction !== fb.Direction.FORWARD && direction !== fb.Direction.BACKWARD) {
            throw new RangeError('Invalid walk direction');
        }
        if (BigInt.asIntN(64, index) !== index) throw new RangeError('Invalid map cursor');
        const builder = new Builder();
        builder.finish(fb.ListEntriesRequest.createListEntriesRequest(builder, builder.createString(map_name),
            layer_index, include_expired, direction, batch_size, index));
        return call(FWStateMapService.ListEntries, builder.asUint8Array(), options);
    },
};
