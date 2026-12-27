// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/objects/ring/controlplane/ringfb/v1';
import {
    decodeCreateRingRequest, decodeDeleteRingRequest, decodeListRingsRequest,
    decodeReadRecordsRequest, decodeShowRingRequest,
} from '@yanet/flatbuffers/ring';
import { ring } from './ring';
import { encodeBatch } from './ringFixture';

const respond = (bytes: Uint8Array, contentType = 'application/flatbuffers'): void => {
    const headers = { 'Content-Type': contentType };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

const sent = (method: string): Uint8Array => {
    const [path, options] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe('/api/objects.ring.controlplane.ringfb.v1.RingService/' + method);
    expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
    return options?.body as Uint8Array;
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('ring', () => {
    it.each([true, false, undefined])('creates a ring with allow_existing=%s', async (allow) => {
        const builder = new Builder();
        builder.finish(fb.CreateRingResponse.createCreateRingResponse(builder));
        respond(builder.asUint8Array());
        const batch = allow === undefined ? undefined : 16;
        await ring.createRing({ name: 'r0', capacity: 1048576n, publish_batch: batch, allow_existing: allow });

        const request = decodeCreateRingRequest(sent('CreateRing'));
        expect(request.name()).toBe('r0');
        expect(request.capacity()).toBe(1048576n);
        expect(request.publishBatch()).toBe(batch ?? 0);
        expect(request.allowExisting()).toBe(allow ?? false);
    });

    it('rejects values that would wrap to a different capacity or batch', async () => {
        vi.stubGlobal('fetch', vi.fn());
        await expect(ring.createRing({ name: 'r0', capacity: 1n << 64n })).rejects.toThrow(RangeError);
        await expect(ring.createRing({ name: 'r0', capacity: 8n, publish_batch: 2 ** 32 })).rejects.toThrow(RangeError);
        expect(fetch).not.toHaveBeenCalled();
    });

    it('lists all ring names and preserves the full capacity field', async () => {
        const rings = [
            { name: 'r0', capacity: 1048576n, publish_batch: 8 },
            { name: '\uFEFFr1', capacity: 2n ** 53n + 1n, publish_batch: 32 },
        ];
        const builder = new Builder();
        const offsets = rings.map(info => fb.RingInfo.createRingInfo(
            builder, builder.createString(info.name), info.capacity, info.publish_batch,
        ));
        const vector = fb.ListRingsResponse.createRingsVector(builder, offsets);
        builder.finish(fb.ListRingsResponse.createListRingsResponse(builder, vector));
        respond(builder.asUint8Array());
        await expect(ring.listRings()).resolves.toEqual(rings);
        decodeListRingsRequest(sent('ListRings'));
    });

    it('shows and deletes the named ring', async () => {
        const builder = new Builder();
        const info = fb.RingInfo.createRingInfo(builder, builder.createString('r0'), 1048576n, 8);
        fb.ShowRingResponse.startShowRingResponse(builder);
        fb.ShowRingResponse.addRing(builder, info);
        builder.finish(fb.ShowRingResponse.endShowRingResponse(builder));
        respond(builder.asUint8Array());
        await expect(ring.showRing({ name: 'r0' })).resolves.toEqual({
            name: 'r0', capacity: 1048576n, publish_batch: 8,
        });
        expect(decodeShowRingRequest(sent('ShowRing')).name()).toBe('r0');

        const reply = new Builder();
        reply.finish(fb.DeleteRingResponse.createDeleteRingResponse(reply));
        respond(reply.asUint8Array());
        await ring.deleteRing({ name: 'r0' });
        expect(decodeDeleteRingRequest(sent('DeleteRing')).name()).toBe('r0');
    });

    it('streams raw bytes, capture metadata and loss before a terminal error', async () => {
        const timestamp = 1754049600123456789n;
        const lostBefore = 2n ** 64n - 1n;
        const data = Uint8Array.of(0, 0xff, 0x80);
        const body = encodeBatch(
            { data, timestamp, packetLen: 64, lostBefore },
            { data: Uint8Array.of(12), timestamp: timestamp + 1n },
        );
        const frame = new Uint8Array(body.length + 5);
        new DataView(frame.buffer).setUint32(1, body.length);
        frame.set(body, 5);
        respond(Uint8Array.of(...frame, 1, 0, 0, 0, 4, 5, 98, 97, 100), 'application/x-flatbuffers-stream');

        const records = ring.readRecords('r0');
        const { value: batch } = await records.next();
        expect(batch.recordsLength()).toBe(2);
        const record = batch.records(0);
        expect(decodeReadRecordsRequest(sent('ReadRecords')).name()).toBe('r0');
        expect(record.dataArray()).toEqual(data);
        expect(record.lostBefore()).toBe(lostBefore);
        const meta = record.meta();
        expect(meta.timestamp()).toBe(timestamp);
        expect([meta.dataSize(), meta.packetLen(), meta.workerIdx(), meta.pipelineIdx(), meta.queue(), meta.deviceId()])
            .toEqual([3, 64, 1, 2, 4, 5]);
        expect(batch.records(1).dataArray()).toEqual(Uint8Array.of(12));
        expect(batch.records(1).lostBefore()).toBe(0n);
        await expect(records.next()).rejects.toMatchObject({ code: 5, message: 'bad' });
    });
});
