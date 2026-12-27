// @vitest-environment node
import { Builder, type Offset } from 'flatbuffers';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MACAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import {
    decodeCreateNeighbourTableRequest, decodeListNeighbourTablesRequest, decodeListNeighboursRequest,
    decodeRemoveNeighbourTableRequest, decodeRemoveNeighboursRequest, decodeUpdateNeighbourTableRequest,
    decodeUpdateNeighboursRequest,
} from '@yanet/flatbuffers/neighbour';
import * as fb from '@yanet/flatbuffers/operators/route/operatorfb/v1';
import { ipAddressToString, writeIPAddress } from './address';
import { neighbours } from './neighbours';

describe('neighbour tables', () => {
    const fetchMock = vi.fn();

    beforeEach(() => {
        fetchMock.mockReset();
        vi.stubGlobal('fetch', fetchMock);
    });

    afterEach(() => vi.unstubAllGlobals());

    /** Queue one binary RPC reply for the next call. */
    const respond = (make: (builder: Builder) => Offset) => {
        const builder = new Builder();
        builder.finish(make(builder));
        fetchMock.mockResolvedValueOnce(new Response(builder.asUint8Array().slice(), {
            headers: { 'Content-Type': 'application/flatbuffers' },
        }));
    };

    /** Read the last binary request after checking its route and media type. */
    const sent = (method: string): Uint8Array => {
        const [path, options] = fetchMock.mock.lastCall!;
        expect(path).toBe('/api/operators.route.operatorfb.v1.NeighbourService/' + method);
        expect(options.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        return options.body;
    };

    it('omits the table for a merged read and retains the winning source, state and addresses', async () => {
        respond(builder => {
            const address = writeIPAddress(builder, '::ffff:192.0.2.1');
            const source = builder.createString('\uFEFFkernel');
            const device = builder.createString('eth0');
            fb.NeighbourEntry.startNeighbourEntry(builder);
            fb.NeighbourEntry.addNextHop(builder, address);
            fb.NeighbourEntry.addLinkAddr(builder, MACAddress.createMACAddress(builder, 0x112233445566n));
            fb.NeighbourEntry.addHardwareAddr(builder, MACAddress.createMACAddress(builder, 0x020304050607n));
            fb.NeighbourEntry.addState(builder, fb.NeighbourState.NUD_STALE);
            fb.NeighbourEntry.addUpdatedAt(builder, 9007199254740993n);
            fb.NeighbourEntry.addSource(builder, source);
            fb.NeighbourEntry.addDevice(builder, device);
            fb.NeighbourEntry.addPriority(builder, 7);
            const entry = fb.NeighbourEntry.endNeighbourEntry(builder);
            const entries = fb.ListNeighboursResponse.createNeighboursVector(builder, [entry]);
            return fb.ListNeighboursResponse.createListNeighboursResponse(builder, entries);
        });
        expect(await neighbours.list()).toEqual({ neighbours: [{
            next_hop: '::ffff:192.0.2.1',
            link_addr: '11:22:33:44:55:66',
            hardware_addr: '02:03:04:05:06:07',
            state: 4,
            updated_at: '9007199254740993',
            source: '\uFEFFkernel',
            priority: 7,
            device: 'eth0',
        }] });
        expect(decodeListNeighboursRequest(sent('List')).tableName()).toBeNull();

        respond(builder => fb.ListNeighboursResponse.createListNeighboursResponse(builder, 0));
        expect(await neighbours.list('static')).toEqual({ neighbours: [] });
        expect(decodeListNeighboursRequest(sent('List')).tableName()).toBe('static');
    });

    it('sends both MAC addresses and removes IPv4 and IPv6 next hops in order', async () => {
        respond(fb.UpdateNeighboursResponse.createUpdateNeighboursResponse);
        await neighbours.updateNeighbours('manual', [{
            next_hop: '192.0.2.1',
            link_addr: 'aa:bb:cc:dd:ee:ff',
            hardware_addr: '00:01:02:03:04:05',
            device: 'eth0',
            priority: 0xffffffff,
        }]);
        const update = decodeUpdateNeighboursRequest(sent('UpdateNeighbours'));
        expect(update.tableName()).toBe('manual');
        const entry = update.entries(0)!;
        expect(ipAddressToString(entry.nextHop()!)).toBe('192.0.2.1');
        expect(entry.linkAddr()!.addr()).toBe(0xaabbccddeeffn);
        expect(entry.hardwareAddr()!.addr()).toBe(0x000102030405n);
        expect(entry.priority()).toBe(0xffffffff);
        expect(entry.device()).toBe('eth0');

        respond(fb.RemoveNeighboursResponse.createRemoveNeighboursResponse);
        const addresses = ['192.0.2.1', '2001:db8::1'];
        await neighbours.removeNeighbours('manual', addresses);
        const remove = decodeRemoveNeighboursRequest(sent('RemoveNeighbours'));
        expect(remove.tableName()).toBe('manual');
        expect(Array.from({ length: remove.nextHopsLength() }, (_, idx) =>
            ipAddressToString(remove.nextHops(idx)!))).toEqual(addresses);
    });

    it('creates, reprioritizes, lists and removes a named table', async () => {
        respond(fb.CreateNeighbourTableResponse.createCreateNeighbourTableResponse);
        await neighbours.createTable('office', 100);
        const create = decodeCreateNeighbourTableRequest(sent('CreateTable'));
        expect(create.name()).toBe('office');
        expect(create.defaultPriority()).toBe(100);

        respond(fb.UpdateNeighbourTableResponse.createUpdateNeighbourTableResponse);
        await neighbours.updateTable('office', 0);
        const update = decodeUpdateNeighbourTableRequest(sent('UpdateTable'));
        expect(update.name()).toBe('office');
        expect(update.defaultPriority()).toBe(0);

        respond(builder => {
            const info = fb.NeighbourTableInfo.createNeighbourTableInfo(builder, builder.createString('office'), 0, 3n, false);
            const tables = fb.ListNeighbourTablesResponse.createTablesVector(builder, [info]);
            return fb.ListNeighbourTablesResponse.createListNeighbourTablesResponse(builder, tables);
        });
        expect(await neighbours.listTables()).toEqual({
            tables: [{ name: 'office', default_priority: 0, entry_count: '3', built_in: false }],
        });
        decodeListNeighbourTablesRequest(sent('ListTables'));

        respond(fb.RemoveNeighbourTableResponse.createRemoveNeighbourTableResponse);
        await neighbours.removeTable('office');
        expect(decodeRemoveNeighbourTableRequest(sent('RemoveTable')).name()).toBe('office');
    });

    it('rejects invalid priorities before they wrap on the wire', async () => {
        for (const value of [-1, 0.1, 2 ** 32, NaN]) {
            await expect(neighbours.updateTable('office', value)).rejects.toThrow(RangeError);
        }
        expect(fetchMock).not.toHaveBeenCalled();
    });

    it('rejects a truncated reply before exposing any neighbour entries', async () => {
        fetchMock.mockResolvedValueOnce(new Response(Uint8Array.of(1, 2, 3), {
            headers: { 'Content-Type': 'application/flatbuffers' },
        }));
        await expect(neighbours.list()).rejects.toThrow();
    });
});
