import { Builder, type Offset } from 'flatbuffers';
import { IPv4Network, IPv6Network } from '@yanet/flatbuffers/common/commonfb/v1';
import {
    bigIntToBytes, bytesToBigInt, countPrefixLength, formatIPFromBytes, isContiguousMask,
    parseIPToBytes, parseStrictPrefixLength,
} from '../utils/netip';

export const network = (text: string, width: 32 | 128) => {
    const parts = text.split('/');
    const address = parseIPToBytes(parts[0]);
    const mask = parts[1] ?? String(width);
    const prefix = parseStrictPrefixLength(mask, width);
    if (parts.length > 2 || !address || address.length * 8 !== width) {
        throw new Error('Invalid network: ' + text);
    }
    let bits: bigint;
    if (prefix !== undefined) {
        bits = (1n << BigInt(width)) - (1n << BigInt(width - prefix));
    } else {
        const bytes = parseIPToBytes(mask);
        if (bytes?.length !== address.length) throw new Error('Invalid network mask: ' + text);
        bits = bytesToBigInt(bytes);
    }
    return { address: bytesToBigInt(address) & bits, mask: bits };
};

const formatNetwork = (address: bigint, mask: bigint, size: number): string => {
    const bytes = bigIntToBytes(mask, size);
    const suffix = isContiguousMask(bytes) ? countPrefixLength(bytes) : formatIPFromBytes(bytes);
    return formatIPFromBytes(bigIntToBytes(address, size)) + '/' + suffix;
};

export const readIPv4 = (value: IPv4Network) =>
    formatNetwork(BigInt(value.addr()!.addr()), BigInt(value.mask()!.addr()), 4);

export const readIPv6 = (value: IPv6Network) => {
    const address = value.addr()!;
    const mask = value.mask()!;
    return formatNetwork((address.hi() << 64n) | address.lo(), (mask.hi() << 64n) | mask.lo(), 16);
};

export const vector = <T>(
    builder: Builder, values: readonly T[] | undefined,
    start: (builder: Builder, size: number) => void, write: (value: T) => void,
): Offset => {
    if (!values?.length) return 0;
    start(builder, values.length);
    for (let idx = values.length - 1; idx >= 0; idx--) write(values[idx]);
    return builder.endVector();
};

export const writeNetworks = (
    builder: Builder, networks: ReturnType<typeof network>[], width: 32 | 128,
    start: (builder: Builder, size: number) => void,
): Offset => vector(builder, networks, start, ({ address, mask }) => {
    if (width === 32) {
        IPv4Network.createIPv4Network(builder, Number(address), Number(mask));
    } else {
        IPv6Network.createIPv6Network(builder, address >> 64n, BigInt.asUintN(64, address),
            mask >> 64n, BigInt.asUintN(64, mask));
    }
});
