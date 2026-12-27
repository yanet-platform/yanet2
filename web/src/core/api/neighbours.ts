import { Builder, Encoding, type Offset } from 'flatbuffers';
import { MACAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import { NeighbourService } from '@yanet/flatbuffers/neighbour';
import * as fb from '@yanet/flatbuffers/operators/route/operatorfb/v1';
import { ipAddressToString, macAddressToString, parseMACAddress, writeIPAddress } from './address';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';

export interface Neighbour {
    next_hop?: string;
    link_addr?: string;
    hardware_addr?: string;
    state?: number;
    updated_at?: string | number;
    source?: string;
    priority?: number;
    device?: string;
}

export interface ListNeighboursResponse {
    neighbours: Neighbour[];
}

export interface NeighbourTableInfo {
    name?: string;
    default_priority?: number;
    entry_count?: string | number;
    built_in?: boolean;
}

export interface ListNeighbourTablesResponse {
    tables: NeighbourTableInfo[];
}

const readNeighbour = (entry: fb.NeighbourEntry): Neighbour => {
    const nextHop = entry.nextHop();
    const link = entry.linkAddr();
    const hardware = entry.hardwareAddr();
    if (!nextHop || !link || !hardware) throw new Error('Missing neighbour address');
    return {
        next_hop: ipAddressToString(nextHop),
        link_addr: macAddressToString(link),
        hardware_addr: macAddressToString(hardware),
        state: entry.state(),
        updated_at: entry.updatedAt().toString(),
        source: decodeString(entry.source(Encoding.UTF8_BYTES)),
        priority: entry.priority(),
        device: decodeString(entry.device(Encoding.UTF8_BYTES)),
    };
};

const priority = (value: number): number => {
    if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) throw new RangeError('Invalid neighbour priority');
    return value;
};

/** The operator supplies the source, state and timestamp of static entries. */
const writeNeighbour = (builder: Builder, entry: Neighbour): Offset => {
    const nextHop = writeIPAddress(builder, entry.next_hop ?? '');
    const link = parseMACAddress(entry.link_addr ?? '');
    const hardware = parseMACAddress(entry.hardware_addr ?? '');
    const device = builder.createString(entry.device ?? '');
    fb.NeighbourEntry.startNeighbourEntry(builder);
    fb.NeighbourEntry.addNextHop(builder, nextHop);
    fb.NeighbourEntry.addLinkAddr(builder, MACAddress.createMACAddress(builder, link));
    fb.NeighbourEntry.addHardwareAddr(builder, MACAddress.createMACAddress(builder, hardware));
    fb.NeighbourEntry.addDevice(builder, device);
    fb.NeighbourEntry.addPriority(builder, priority(entry.priority ?? 0));
    return fb.NeighbourEntry.endNeighbourEntry(builder);
};

export const neighbours = {
    list: async (table?: string, options?: CallOptions): Promise<ListNeighboursResponse> => {
        const builder = new Builder();
        const name = table ? builder.createString(table) : 0;
        builder.finish(fb.ListNeighboursRequest.createListNeighboursRequest(builder, name));
        const response = await call(NeighbourService.List, builder.asUint8Array(), options);
        const neighbours = Array.from({ length: response.neighboursLength() }, (_, idx) =>
            readNeighbour(response.neighbours(idx)!));
        return { neighbours };
    },

    listTables: async (options?: CallOptions): Promise<ListNeighbourTablesResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListNeighbourTablesRequest.createListNeighbourTablesRequest(builder));
        const response = await call(NeighbourService.ListTables, builder.asUint8Array(), options);
        const tables = Array.from({ length: response.tablesLength() }, (_, idx) => {
            const table = response.tables(idx)!;
            return {
                name: decodeString(table.name(Encoding.UTF8_BYTES)),
                default_priority: table.defaultPriority(),
                entry_count: table.entryCount().toString(),
                built_in: table.builtIn(),
            };
        });
        return { tables };
    },

    updateNeighbours: async (table: string, entries: Neighbour[], options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        const offsets = entries.map(entry => writeNeighbour(builder, entry));
        const vector = fb.UpdateNeighboursRequest.createEntriesVector(builder, offsets);
        builder.finish(fb.UpdateNeighboursRequest.createUpdateNeighboursRequest(builder, builder.createString(table), vector));
        await call(NeighbourService.UpdateNeighbours, builder.asUint8Array(), options);
    },

    removeNeighbours: async (table: string, nextHops: string[], options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        const offsets = nextHops.map(address => writeIPAddress(builder, address));
        const vector = fb.RemoveNeighboursRequest.createNextHopsVector(builder, offsets);
        builder.finish(fb.RemoveNeighboursRequest.createRemoveNeighboursRequest(builder, builder.createString(table), vector));
        await call(NeighbourService.RemoveNeighbours, builder.asUint8Array(), options);
    },

    createTable: async (name: string, defaultPriority: number, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.CreateNeighbourTableRequest.createCreateNeighbourTableRequest(
            builder, builder.createString(name), priority(defaultPriority)));
        await call(NeighbourService.CreateTable, builder.asUint8Array(), options);
    },

    updateTable: async (name: string, defaultPriority: number, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.UpdateNeighbourTableRequest.createUpdateNeighbourTableRequest(
            builder, builder.createString(name), priority(defaultPriority)));
        await call(NeighbourService.UpdateTable, builder.asUint8Array(), options);
    },

    removeTable: async (name: string, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.RemoveNeighbourTableRequest.createRemoveNeighbourTableRequest(builder, builder.createString(name)));
        await call(NeighbourService.RemoveTable, builder.asUint8Array(), options);
    },
};
