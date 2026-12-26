// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { IPAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import {
    decodeCreateMapRequest, decodeDeleteMapRequest, decodeGetMapStatsRequest, decodeListEntriesRequest,
    decodeListMapsRequest,
} from '@yanet/flatbuffers/fwstatemap';
import * as fb from '@yanet/flatbuffers/objects/fwstate/controlplane/fwstatemapfb/v1';
import { decodeString } from './fb';
import { formatStateAddress, fwstatemap } from './fwstatemap';

/** Serve the supplied bytes as one FlatBuffers HTTP response. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

/** Return the first request body after checking the RPC path and media type. */
const sent = (method: string): Uint8Array => {
    const [path, options] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe('/api/objects.fwstate.controlplane.fwstatemapfb.v1.FWStateMapService/' + method);
    expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
    return options?.body as Uint8Array;
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Firewall state maps', () => {
    it('uses a dotted tail only for IPv4-mapped IPv6 addresses', () => {
        const ipv4 = Uint8Array.of(192, 0, 2, 1);
        const mapped = Uint8Array.of(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, ...ipv4);
        const ipv6 = Uint8Array.of(0x20, 1, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0xff, 0xff, ...ipv4);
        expect(formatStateAddress(ipv4)).toBe('192.0.2.1');
        expect(formatStateAddress(mapped)).toBe('::ffff:192.0.2.1');
        expect(formatStateAddress(ipv6)).toBe('2001:db8::ffff:c000:201');
        expect(formatStateAddress(new Uint8Array())).toBe('');
        expect(formatStateAddress(null)).toBe('');
        expect(formatStateAddress(undefined)).toBe('');
    });

    it('pairs names and kinds by position and preserves an initial byte order mark', async () => {
        const builder = new Builder();
        const names = ['__proto__', '\uFEFFfw6', 'sessions'];
        const kinds = [fb.Kind.V4, fb.Kind.V6, fb.Kind.NAT64];
        const maps = fb.ListMapsResponse.createMapsVector(builder, names.map(name => builder.createString(name)));
        const types = fb.ListMapsResponse.createKindsVector(builder, kinds);
        builder.finish(fb.ListMapsResponse.createListMapsResponse(builder, maps, types));
        respond(builder.asUint8Array());

        expect([...(await fwstatemap.listMaps())]).toEqual(names.map((name, idx) => [name, kinds[idx]]));
        decodeListMapsRequest(sent('ListMaps'));
    });

    it('rejects a listing missing the kind of a map', async () => {
        const builder = new Builder();
        const maps = fb.ListMapsResponse.createMapsVector(builder, [builder.createString('fw4')]);
        builder.finish(fb.ListMapsResponse.createListMapsResponse(builder, maps, 0));
        respond(builder.asUint8Array());

        await expect(fwstatemap.listMaps()).rejects.toThrow('different lengths');
    });

    it('sends the stash size and leaves table sizing to the server', async () => {
        const name = '\uFEFFfw6';
        const builder = new Builder();
        builder.finish(fb.CreateMapResponse.createCreateMapResponse(builder));
        respond(builder.asUint8Array());
        await fwstatemap.createMap({ name, kind: fb.Kind.V6, stash_size: 4096n });
        const request = decodeCreateMapRequest(sent('CreateMap'));
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe(name);
        expect(request.kind()).toBe(fb.Kind.V6);
        expect(request.stashSize()).toBe(4096n);
        expect([request.indexSize(), request.extraBucketCount(), request.workerCount()]).toEqual([0, 0, 0]);

        const reply = new Builder();
        reply.finish(fb.DeleteMapResponse.createDeleteMapResponse(reply));
        respond(reply.asUint8Array());
        await fwstatemap.deleteMap({ name });
        expect(decodeString(decodeDeleteMapRequest(sent('DeleteMap')).name(Encoding.UTF8_BYTES))).toBe(name);
    });

    it('keeps both NAT64 tables and their full width counters', async () => {
        const builder = new Builder();
        const count = 2n ** 53n + 1n;
        const lan = fb.MapStats.createMapStats(builder, 16, 8, 2, 1, count, 0n, 64n, 0, 0);
        const wan = fb.MapStats.createMapStats(builder, 32, 4, 3, 2, 7n, count, 128n, 0, 1);
        fb.GetMapStatsResponse.startGetMapStatsResponse(builder);
        fb.GetMapStatsResponse.addStats(builder, lan);
        fb.GetMapStatsResponse.addWanStats(builder, wan);
        builder.finish(fb.GetMapStatsResponse.endGetMapStatsResponse(builder));
        respond(builder.asUint8Array());

        const response = await fwstatemap.getMapStats({ name: 'sessions' });
        expect(decodeGetMapStatsRequest(sent('GetMapStats')).name()).toBe('sessions');
        expect(response.stats()?.totalElements()).toBe(count);
        expect(response.wanStats()?.maxDeadline()).toBe(count);
        expect(response.wanStats()?.staleLayerCount()).toBe(1);
    });

    it('preserves a backward cursor, address octets, packet counters and layer generation', async () => {
        const builder = new Builder();
        const address = (bytes: Uint8Array) =>
            IPAddress.createIPAddress(builder, IPAddress.createAddrVector(builder, bytes));
        const src = address(Uint8Array.of(192, 0, 2, 1));
        const dst = address(Uint8Array.of(192, 0, 2, 2));
        fb.FwStateKey.startFwStateKey(builder);
        fb.FwStateKey.addProto(builder, 6);
        fb.FwStateKey.addSrcPort(builder, 1024);
        fb.FwStateKey.addDstPort(builder, 443);
        fb.FwStateKey.addSrcAddr(builder, src);
        fb.FwStateKey.addDstAddr(builder, dst);
        const key = fb.FwStateKey.endFwStateKey(builder);
        const generation = 2n ** 64n - 1n;
        fb.FwStateEntry.startFwStateEntry(builder);
        fb.FwStateEntry.addKey(builder, key);
        fb.FwStateEntry.addIdx(builder, 7);
        fb.FwStateEntry.addValue(builder, fb.FwStateValue.createFwStateValue(builder, true, 3, 1n, 2n, 4n, generation));
        const entry = fb.FwStateEntry.endFwStateEntry(builder);
        const entries = fb.ListEntriesResponse.createEntriesVector(builder, [entry]);
        builder.finish(fb.ListEntriesResponse.createListEntriesResponse(builder, entries, false, -1n, generation));
        respond(builder.asUint8Array());

        const page = await fwstatemap.listEntriesPage({
            map_name: 'fw4', layer_index: 2, include_expired: true,
            direction: fb.Direction.BACKWARD, batch_size: 1, index: 2n ** 53n + 1n,
        });
        const request = decodeListEntriesRequest(sent('ListEntries'));
        expect(request.mapName()).toBe('fw4');
        expect(request.layerIndex()).toBe(2);
        expect(request.includeExpired()).toBe(true);
        expect(request.direction()).toBe(fb.Direction.BACKWARD);
        expect(request.batchSize()).toBe(1);
        expect(request.index()).toBe(2n ** 53n + 1n);
        expect(page.generation()).toBe(generation);
        expect(page.index()).toBe(-1n);
        expect(page.hasMore()).toBe(false);
        expect(page.entries(0)?.idx()).toBe(7);
        expect(formatStateAddress(page.entries(0)?.key()?.srcAddr()?.addrArray())).toBe('192.0.2.1');
        expect(page.entries(0)?.value()?.packetsForward()).toBe(generation);
    });

    it('rejects out of range request fields before sending them', async () => {
        vi.stubGlobal('fetch', vi.fn());
        await expect(fwstatemap.createMap({ name: 'fw4', kind: fb.Kind.V4, stash_size: -1n })).rejects.toThrow(RangeError);
        const request = {
            map_name: 'fw4', layer_index: 0, include_expired: false,
            direction: fb.Direction.FORWARD, batch_size: 64, index: 0n,
        };
        await expect(fwstatemap.listEntriesPage({ ...request, layer_index: 2 ** 32 })).rejects.toThrow(RangeError);
        await expect(fwstatemap.listEntriesPage({ ...request, index: 2n ** 63n })).rejects.toThrow(RangeError);
        expect(fetch).not.toHaveBeenCalled();
    });

    it('rejects a truncated reply before exposing map statistics', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(fwstatemap.getMapStats({ name: 'fw4' })).rejects.toThrow('Invalid FlatBuffers');
    });
});
