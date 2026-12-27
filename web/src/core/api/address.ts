import type { Builder, Offset } from 'flatbuffers';
import { IPAddress, type MACAddress } from '@yanet/flatbuffers/common/commonfb/v1';
import { formatMACFromBytes, parseMACToBytes } from '../utils/mac';
import { bigIntToBytes, bytesToBigInt, formatIPFromBytes, parseIPToBytes } from '../utils/netip';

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
