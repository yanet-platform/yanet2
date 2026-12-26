import { Builder } from 'flatbuffers';
import * as common from '@yanet/flatbuffers/common/commonfb/v1';
import { DecapService } from '@yanet/flatbuffers/decap';
import * as fb from '@yanet/flatbuffers/modules/decap/controlplane/decapfb/v1';
import { bigIntToBytes, formatIPFromBytes, IPv4Prefix, IPv6Prefix } from '../utils/netip';
import type { CallOptions } from './client';
import { call } from './fb';

export interface ShowConfigRequest {
    name?: string;
}

export interface ShowConfigResponse {
    prefixes4?: string[];
    prefixes6?: string[];
}

export interface DecapUpdateConfigRequest {
    name?: string;
    prefixes4?: string[];
    prefixes6?: string[];
}

export interface DecapUpdateConfigResponse { }

const network = (address: bigint, width: 32 | 128, length: number): bigint => {
    if (length > width) throw new RangeError('Invalid prefix length ' + length);
    const hostBits = BigInt(width - length);
    return (address >> hostBits) << hostBits;
};

const formatPrefix = (address: bigint, width: 32 | 128, length: number): string => {
    const base = network(address, width, length);
    // Keep the dotted tail that identifies mapped addresses in existing drafts.
    const mapped = width === 128 && (base >> 32n) === 0xffffn;
    const bytes = bigIntToBytes(base, mapped ? 4 : width / 8);
    return (mapped ? '::ffff:' : '') + formatIPFromBytes(bytes) + '/' + length;
};

export const decap = {
    showConfig: async (request: ShowConfigRequest, options?: CallOptions): Promise<ShowConfigResponse> => {
        const builder = new Builder();
        builder.finish(fb.ShowConfigRequest.createShowConfigRequest(builder, builder.createString(request.name ?? '')));
        const response = await call(DecapService.ShowConfig, builder.asUint8Array(), options);
        const prefix4 = new common.IPv4Prefix();
        const prefix6 = new common.IPv6Prefix();
        const address4 = new common.IPv4Address();
        const address6 = new common.IPv6Address();
        return {
            prefixes4: Array.from({ length: response.prefixes4Length() }, (_, idx) => {
                const prefix = response.prefixes4(idx, prefix4)!;
                return formatPrefix(BigInt(prefix.addr(address4)!.addr()), 32, prefix.prefixLen());
            }),
            prefixes6: Array.from({ length: response.prefixes6Length() }, (_, idx) => {
                const prefix = response.prefixes6(idx, prefix6)!;
                const address = prefix.addr(address6)!;
                return formatPrefix((address.hi() << 64n) | address.lo(), 128, prefix.prefixLen());
            }),
        };
    },

    updateConfig: async (request: DecapUpdateConfigRequest, options?: CallOptions): Promise<DecapUpdateConfigResponse> => {
        const { prefixes4 = [], prefixes6 = [] } = request;
        const builder = new Builder();
        fb.UpdateConfigRequest.startPrefixes4Vector(builder, prefixes4.length);
        for (let idx = prefixes4.length - 1; idx >= 0; idx--) {
            const prefix = IPv4Prefix.parse(prefixes4[idx]);
            if (!prefix.ok) throw new Error('Invalid IPv4 prefix ' + prefixes4[idx]);
            const { address, prefixLength } = prefix.value;
            const base = network(BigInt(address.toNumber() >>> 0), 32, prefixLength);
            common.IPv4Prefix.createIPv4Prefix(builder, Number(base), prefixLength);
        }
        const offset4 = builder.endVector();

        fb.UpdateConfigRequest.startPrefixes6Vector(builder, prefixes6.length);
        for (let idx = prefixes6.length - 1; idx >= 0; idx--) {
            const prefix = IPv6Prefix.parse(prefixes6[idx]);
            if (!prefix.ok) throw new Error('Invalid IPv6 prefix ' + prefixes6[idx]);
            const { address, prefixLength } = prefix.value;
            const base = network(address.toBigInt(), 128, prefixLength);
            common.IPv6Prefix.createIPv6Prefix(builder, base >> 64n, BigInt.asUintN(64, base), prefixLength);
        }
        const offset6 = builder.endVector();
        const name = builder.createString(request.name ?? '');
        builder.finish(fb.UpdateConfigRequest.createUpdateConfigRequest(builder, name, offset4, offset6));
        await call(DecapService.UpdateConfig, builder.asUint8Array(), options);
        return {};
    },
};
