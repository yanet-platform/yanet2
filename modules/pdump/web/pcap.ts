import type { CapturedPacket } from './types';

const PCAP_GLOBAL_HEADER_BYTES = 24;
const PCAP_PACKET_HEADER_BYTES = 16;
const PCAP_LINKTYPE_ETHERNET = 1;

// Both the CLI and the web export pcap with nanosecond resolution.
const PCAP_MAGIC_NANOSECOND = 0xa1b23c4d;
const NANOS_PER_SECOND = 1_000_000_000n;

/** Splitting seconds from nanoseconds before conversion preserves sub-millisecond precision. */
export const createPcapBuffer = (records: CapturedPacket[]): ArrayBuffer => {
    let totalSize = PCAP_GLOBAL_HEADER_BYTES;
    for (const packet of records) {
        totalSize += PCAP_PACKET_HEADER_BYTES + packet.parsed.raw.length;
    }

    const buffer = new ArrayBuffer(totalSize);
    const view = new DataView(buffer);
    const bytes = new Uint8Array(buffer);

    view.setUint32(0, PCAP_MAGIC_NANOSECOND, true);
    view.setUint16(4, 2, true);
    view.setUint16(6, 4, true);
    view.setInt32(8, 0, true);
    view.setUint32(12, 0, true);
    view.setUint32(16, 65535, true);
    view.setUint32(20, PCAP_LINKTYPE_ETHERNET, true);

    let offset = PCAP_GLOBAL_HEADER_BYTES;
    for (const packet of records) {
        const payload = packet.parsed.raw;
        const capturedLength = payload.length;
        const originalLength = packet.packetLen;
        const timestamp = packet.timestampNs;
        const tsSec = Number(timestamp / NANOS_PER_SECOND);
        const tsNsec = Number(timestamp % NANOS_PER_SECOND);

        view.setUint32(offset, tsSec, true);
        view.setUint32(offset + 4, tsNsec, true);
        view.setUint32(offset + 8, capturedLength, true);
        view.setUint32(offset + 12, originalLength, true);
        offset += PCAP_PACKET_HEADER_BYTES;

        bytes.set(payload, offset);
        offset += capturedLength;
    }

    return buffer;
};
