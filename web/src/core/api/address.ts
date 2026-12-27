import type { Builder, Offset } from 'flatbuffers';
import { IPAddress, IPPrefix, IPv4Prefix, IPv6Prefix, type MACAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import { formatMACFromBytes, parseMACToBytes } from '../utils/mac';
import {
    bigIntToBytes, bytesToBigInt, formatIPFromBytes, IPv4Prefix as IPv4Network, parseCIDRPrefix, parseIPToBytes,
} from '../utils/netip';

/** Keep the dotted IPv4 tail of mapped IPv6 addresses. */
export const formatAddressBytes = (bytes?: Uint8Array | null): string => {
    if (!bytes) return '';
    if (bytes.length === 16 && bytes[10] === 0xff && bytes[11] === 0xff &&
        bytes.subarray(0, 10).every(byte => byte === 0)) {
        return '::ffff:' + formatIPFromBytes(bytes.subarray(12));
    }
    return formatIPFromBytes(bytes);
};

export const ipAddressToString = (address: IPAddress): string => {
    const text = formatAddressBytes(address.addrArray());
    if (!text) throw new RangeError('Expected an IPv4 or IPv6 address');
    return text;
};

export const writeIPAddress = (builder: Builder, text: string): Offset => {
    const bytes = parseIPToBytes(text);
    if (!bytes) throw new RangeError('Invalid IP address ' + text);
    return IPAddress.createIPAddress(builder, IPAddress.createAddrVector(builder, bytes));
};

export const network = (address: bigint, width: 32 | 128, length: number): bigint => {
    if (length > width) throw new RangeError('Invalid prefix length ' + length);
    const hostBits = BigInt(width - length);
    return (address >> hostBits) << hostBits;
};

export const formatPrefix = (address: bigint, width: 32 | 128, length: number): string => {
    const base = network(address, width, length);
    const mapped = width === 128 && (base >> 32n) === 0xffffn;
    const bytes = bigIntToBytes(base, mapped ? 4 : width / 8);
    return (mapped ? '::ffff:' : '') + formatIPFromBytes(bytes) + '/' + length;
};

export const ipPrefixToString = (prefix: IPPrefix): string => {
    const v4 = prefix.v4();
    const v6 = prefix.v6();
    if (v4 && !v6) return formatPrefix(BigInt(v4.addr()!.addr()), 32, v4.prefixLen());
    if (v6 && !v4) {
        const address = v6.addr()!;
        return formatPrefix((address.hi() << 64n) | address.lo(), 128, v6.prefixLen());
    }
    throw new RangeError('Expected exactly one IP prefix family');
};

export const writeIPPrefix = (builder: Builder, text: string): Offset => {
    const parsed = parseCIDRPrefix(text);
    if (!parsed.ok) throw new RangeError('Invalid IP prefix ' + text);
    const prefix = parsed.value;
    const length = prefix.prefixLength;
    IPPrefix.startIPPrefix(builder);
    if (prefix instanceof IPv4Network) {
        const base = network(BigInt(prefix.address.toNumber() >>> 0), 32, length);
        IPPrefix.addV4(builder, IPv4Prefix.createIPv4Prefix(builder, Number(base), length));
    } else {
        const base = network(prefix.address.toBigInt(), 128, length);
        IPPrefix.addV6(builder, IPv6Prefix.createIPv6Prefix(builder, base >> 64n, BigInt.asUintN(64, base), length));
    }
    return IPPrefix.endIPPrefix(builder);
};

export const macAddressToString = (address: MACAddress): string => {
    const value = address.addr();
    if (value >> 48n) throw new RangeError('Expected an EUI-48 address');
    return formatMACFromBytes(bigIntToBytes(value, 6));
};

export const parseMACAddress = (text: string): bigint => {
    const bytes = parseMACToBytes(text);
    if (!bytes) throw new RangeError('Invalid MAC address ' + text);
    return bytesToBigInt(bytes);
};
