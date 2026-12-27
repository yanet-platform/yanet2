import { describe, expect, it } from 'vitest';
import { createPcapBuffer } from './pcap';
import type { CapturedPacket } from './types';

const makePacket = (options: {
    raw: Uint8Array;
    timestamp: Date;
    metaTimestamp: bigint;
    packetLen?: number;
}): CapturedPacket => ({
    id: 0,
    timestamp: options.timestamp,
    timestampNs: options.metaTimestamp,
    packetLen: options.packetLen ?? options.raw.length,
    workerIdx: 0,
    pipelineIdx: 0,
    queue: 0,
    deviceId: 0,
    parsed: {
        payloadOffset: 0,
        payloadLength: options.raw.length,
        raw: options.raw,
    },
});

const readGlobalHeader = (buffer: ArrayBuffer) => {
    const view = new DataView(buffer);
    return {
        magic: view.getUint32(0, true),
        versionMajor: view.getUint16(4, true),
        versionMinor: view.getUint16(6, true),
        snaplen: view.getUint32(16, true),
        linktype: view.getUint32(20, true),
    };
};

const readPacketHeader = (buffer: ArrayBuffer, offset: number) => {
    const view = new DataView(buffer);
    return {
        tsSec: view.getUint32(offset, true),
        tsFrac: view.getUint32(offset + 4, true),
        inclLen: view.getUint32(offset + 8, true),
        origLen: view.getUint32(offset + 12, true),
    };
};

describe('createPcapBuffer', () => {
    it('keeps sub-millisecond resolution the arrival Date would truncate', () => {
        const packet = makePacket({
            raw: new Uint8Array([1, 2, 3]),
            timestamp: new Date(1754049600123),
            metaTimestamp: 1754049600123456789n,
        });

        const buffer = createPcapBuffer([packet]);
        const header = readPacketHeader(buffer, 24);

        expect(header.tsSec).toBe(1754049600);
        expect(header.tsFrac).toBe(123456789);
    });

    it('handles a zero nanosecond remainder', () => {
        const packet = makePacket({
            raw: new Uint8Array([1]),
            timestamp: new Date(1754049600000),
            metaTimestamp: 1754049600000000000n,
        });

        const buffer = createPcapBuffer([packet]);
        const header = readPacketHeader(buffer, 24);

        expect(header.tsSec).toBe(1754049600);
        expect(header.tsFrac).toBe(0);
    });

    it('handles a remainder just below the second boundary', () => {
        const packet = makePacket({
            raw: new Uint8Array([1]),
            timestamp: new Date(1754049600999),
            metaTimestamp: 1754049600999999999n,
        });

        const buffer = createPcapBuffer([packet]);
        const header = readPacketHeader(buffer, 24);

        expect(header.tsSec).toBe(1754049600);
        expect(header.tsFrac).toBe(999999999);
    });

    it('writes a nanosecond-resolution pcap global header', () => {
        const packet = makePacket({
            raw: new Uint8Array([1, 2]),
            timestamp: new Date(1754049600123),
            metaTimestamp: 1754049600123456789n,
        });

        const buffer = createPcapBuffer([packet]);
        const header = readGlobalHeader(buffer);

        expect(header.magic).toBe(0xa1b23c4d);
        expect(header.versionMajor).toBe(2);
        expect(header.versionMinor).toBe(4);
        expect(header.snaplen).toBe(65535);
        expect(header.linktype).toBe(1);
    });

    it('keeps a zero dataplane timestamp even when the arrival Date is later', () => {
        const packet = makePacket({
            raw: new Uint8Array([1]),
            timestamp: new Date(1754049600123),
            metaTimestamp: 0n,
        });

        const buffer = createPcapBuffer([packet]);
        const header = readPacketHeader(buffer, 24);

        expect(header.tsSec).toBe(0);
        expect(header.tsFrac).toBe(0);
    });

    it('writes payload and lengths correctly across multiple records', () => {
        const rawA = new Uint8Array([1, 2, 3]);
        const rawB = new Uint8Array([4, 5]);
        const packetA = makePacket({
            raw: rawA,
            timestamp: new Date(1754049600000),
            metaTimestamp: 1754049600000000000n,
            packetLen: 10,
        });
        const packetB = makePacket({
            raw: rawB,
            timestamp: new Date(1754049601000),
            metaTimestamp: 1754049601000000000n,
        });

        const buffer = createPcapBuffer([packetA, packetB]);

        expect(buffer.byteLength).toBe(24 + (16 + rawA.length) + (16 + rawB.length));

        const headerA = readPacketHeader(buffer, 24);
        expect(headerA.inclLen).toBe(rawA.length);
        expect(headerA.origLen).toBe(10);

        const bytes = new Uint8Array(buffer);
        expect(Array.from(bytes.slice(24 + 16, 24 + 16 + rawA.length))).toEqual(Array.from(rawA));

        const offsetB = 24 + 16 + rawA.length;
        const headerB = readPacketHeader(buffer, offsetB);
        expect(headerB.inclLen).toBe(rawB.length);
        expect(headerB.origLen).toBe(rawB.length);

        expect(
            Array.from(bytes.slice(offsetB + 16, offsetB + 16 + rawB.length))
        ).toEqual(Array.from(rawB));
    });
});
