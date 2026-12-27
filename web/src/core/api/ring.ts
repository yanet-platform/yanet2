import { Builder, Encoding } from 'flatbuffers';
import * as fb from '@yanet/flatbuffers/objects/ring/controlplane/ringfb/v1';
import { RingService } from '@yanet/flatbuffers/ring';
import type { CallOptions } from './client';
import { call, decodeString, stream } from './fb';

export type { Record as RingRecord } from '@yanet/flatbuffers/objects/ring/controlplane/ringfb/v1';

// The dataplane stores capacity in 32 bits and may impose a lower
// allocation limit depending on the build.
export const RING_MAX_CAPACITY = 2 ** 32 - 1;
export const RING_DEFAULT_PUBLISH_BATCH = 8;
export const RING_MAX_PUBLISH_BATCH = 1024;

export interface RingInfo {
    name: string;
    capacity: bigint;
    publish_batch: number;
}

const ringInfo = (info: fb.RingInfo): RingInfo => ({
    name: decodeString(info.name(Encoding.UTF8_BYTES)),
    capacity: info.capacity(),
    publish_batch: info.publishBatch(),
});

export interface CreateRingRequest {
    name: string;
    capacity: bigint;
    publish_batch?: number;
    allow_existing?: boolean;
}

export const ring = {
    createRing: async (request: CreateRingRequest, options?: CallOptions): Promise<void> => {
        const { name, capacity, publish_batch: batch = 0, allow_existing: allow = false } = request;
        if (BigInt.asUintN(64, capacity) !== capacity) throw new RangeError('Invalid ring capacity');
        if (!Number.isInteger(batch) || batch < 0 || batch > RING_MAX_PUBLISH_BATCH) {
            throw new RangeError('Invalid ring publish batch');
        }
        const builder = new Builder();
        builder.finish(fb.CreateRingRequest.createCreateRingRequest(
            builder, builder.createString(name), capacity, batch, allow,
        ));
        await call(RingService.CreateRing, builder.asUint8Array(), options);
    },

    listRings: async (options?: CallOptions): Promise<RingInfo[]> => {
        const builder = new Builder();
        builder.finish(fb.ListRingsRequest.createListRingsRequest(builder));
        const response = await call(RingService.ListRings, builder.asUint8Array(), options);
        const info = new fb.RingInfo();
        return Array.from({ length: response.ringsLength() }, (_, idx) => ringInfo(response.rings(idx, info)!));
    },

    showRing: async ({ name }: { name: string }, options?: CallOptions): Promise<RingInfo> => {
        const builder = new Builder();
        builder.finish(fb.ShowRingRequest.createShowRingRequest(builder, builder.createString(name)));
        const response = await call(RingService.ShowRing, builder.asUint8Array(), options);
        const info = response.ring();
        if (!info) throw new Error('Missing ring description');
        return ringInfo(info);
    },

    deleteRing: async ({ name }: { name: string }, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.DeleteRingRequest.createDeleteRingRequest(builder, builder.createString(name)));
        await call(RingService.DeleteRing, builder.asUint8Array(), options);
    },

    readRecords: (name: string, options?: CallOptions) => {
        const builder = new Builder();
        builder.finish(fb.ReadRecordsRequest.createReadRecordsRequest(builder, builder.createString(name)));
        return stream(RingService.ReadRecords, builder.asUint8Array(), options);
    },
};
