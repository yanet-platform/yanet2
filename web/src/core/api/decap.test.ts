// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { IPv4Prefix, IPv6Prefix } from '@yanet/flatbuffers/common/commonfb/v1';
import { decodeShowConfigRequest, decodeUpdateConfigRequest } from '@yanet/flatbuffers/decap';
import { ShowConfigResponse, UpdateConfigResponse } from '@yanet/flatbuffers/modules/decap/controlplane/decapfb/v1';
import { decap } from './decap';
import { decodeString } from './fb';

/** Serve one binary response at the HTTP boundary. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Decapsulation prefixes', () => {
    it('sends both vectors in input order and masks host bits without narrowing IPv6', async () => {
        const builder = new Builder();
        builder.finish(UpdateConfigResponse.createUpdateConfigResponse(builder));
        respond(builder.asUint8Array());
        await decap.updateConfig({
            name: '\uFEFFtunnel',
            prefixes4: ['192.0.2.9/24', '10.0.0.1/0'],
            prefixes6: ['fedc:ba98:7654:3210:ffff:ffff:ffff:ffff/96', '::ffff:192.0.2.9/120'],
        });
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/modules.decap.controlplane.decapfb.v1.DecapService/UpdateConfig');
        expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        const request = decodeUpdateConfigRequest(options?.body as Uint8Array);
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe('\uFEFFtunnel');
        expect(request.prefixes4Length()).toBe(2);
        expect(request.prefixes4(0)?.addr()?.addr()).toBe(0xc0000200);
        expect(request.prefixes4(0)?.prefixLen()).toBe(24);
        expect(request.prefixes4(1)?.addr()?.addr()).toBe(0);
        expect(request.prefixes6Length()).toBe(2);
        expect(request.prefixes6(0)?.addr()?.hi()).toBe(0xfedcba9876543210n);
        expect(request.prefixes6(0)?.addr()?.lo()).toBe(0xffffffff00000000n);
        expect(request.prefixes6(1)?.addr()?.lo()).toBe(0xffffc0000200n);
        expect(request.prefixes6(1)?.prefixLen()).toBe(120);
    });

    it('reads canonical CIDR strings and keeps IPv4-mapped networks in the IPv6 list', async () => {
        const builder = new Builder();
        ShowConfigResponse.startPrefixes4Vector(builder, 1);
        IPv4Prefix.createIPv4Prefix(builder, 0xc0000201, 24);
        const offset4 = builder.endVector();
        ShowConfigResponse.startPrefixes6Vector(builder, 2);
        IPv6Prefix.createIPv6Prefix(builder, 0x20010db800000000n, 1n, 128);
        IPv6Prefix.createIPv6Prefix(builder, 0n, 0xffffc0000201n, 120);
        const offset6 = builder.endVector();
        builder.finish(ShowConfigResponse.createShowConfigResponse(builder, offset4, offset6));
        respond(builder.asUint8Array());
        expect(await decap.showConfig({ name: 'tunnel' })).toEqual({
            prefixes4: ['192.0.2.0/24'],
            prefixes6: ['::ffff:192.0.2.0/120', '2001:db8::1/128'],
        });
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/modules.decap.controlplane.decapfb.v1.DecapService/ShowConfig');
        expect(decodeShowConfigRequest(options?.body as Uint8Array).name()).toBe('tunnel');
    });

    it.each([
        { prefixes4: ['::ffff:192.0.2.1/120'] },
        { prefixes6: ['192.0.2.1/24'] },
        { prefixes6: ['2001:db8::1/129'] },
        { prefixes4: ['192.0.2.0/024'] },
        { prefixes4: ['10.0.0.1'] },
    ])('rejects invalid CIDR input %j before publishing', async request => {
        vi.stubGlobal('fetch', vi.fn());
        await expect(decap.updateConfig(request)).rejects.toThrow('Invalid');
        expect(fetch).not.toHaveBeenCalled();
    });

    it('can clear both sets and rejects truncated acknowledgements', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(decap.updateConfig({ name: 'tunnel' })).rejects.toThrow('Invalid FlatBuffers');
        const [, options] = vi.mocked(fetch).mock.calls[0];
        const request = decodeUpdateConfigRequest(options?.body as Uint8Array);
        expect(request.prefixes4Length()).toBe(0);
        expect(request.prefixes6Length()).toBe(0);
    });
});
