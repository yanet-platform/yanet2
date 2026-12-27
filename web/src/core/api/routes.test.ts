// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/modules/route/controlplane/routefb/v1';
import { decodeListConfigsRequest, decodeShowFIBRequest, decodeUpdateFIBRequest } from '@yanet/flatbuffers/route';
import { decodeString } from './fb';
import { route } from './routes';

/** Serve a binary RPC response through the actual HTTP client. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

/** Inspect the outgoing bytes at the matching route service endpoint. */
const sent = (method: string): Uint8Array => {
    const [path, options] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe('/api/modules.route.controlplane.routefb.v1.RouteService/' + method);
    expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
    return options?.body as Uint8Array;
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Route forwarding tables', () => {
    it('lists configuration names without dropping a leading byte order mark', async () => {
        const builder = new Builder();
        const names = ['route0', '\uFEFFroute'];
        const offsets = fb.ListConfigsResponse.createConfigsVector(builder, names.map(name => builder.createString(name)));
        builder.finish(fb.ListConfigsResponse.createListConfigsResponse(builder, offsets));
        respond(builder.asUint8Array());
        expect(await route.listConfigs()).toEqual({ configs: names });
        decodeListConfigsRequest(sent('ListConfigs'));
    });

    it('round trips ordered ranges, MAC octets, counters and uncounted hosts through the shared layout', async () => {
        const name = '\uFEFFroute0';
        const hop = { src_mac: '00:01:02:03:04:05', dst_mac: 'ff:ff:ff:ff:ff:ff', device: 'eth0' };
        const entries = [
            { range: { start: '0.0.0.0', end: '255.255.255.255' }, nexthops: [{ ...hop, counter: 'nexthop_a' }] },
            { range: { start: '10.0.0.1', end: '10.0.0.7' }, nexthops: [] },
        ];
        const hosts = [{ address: '::ffff:192.0.2.7', nexthop: { ...hop, counter: '' } }];
        const builder = new Builder();
        builder.finish(fb.UpdateFIBResponse.createUpdateFIBResponse(builder));
        respond(builder.asUint8Array());
        await route.updateFIB({ module_name: name, entries, hosts });
        const bytes = sent('UpdateFIB');
        const update = decodeUpdateFIBRequest(bytes);
        expect(decodeString(update.moduleName(Encoding.UTF8_BYTES))).toBe(name);
        expect(update.entries(0)?.nexthops(0)?.srcMac()?.addr()).toBe(0x000102030405n);
        expect(update.hosts(0)?.nexthop()?.dstMac()?.addr()).toBe(0xffffffffffffn);
        expect(update.entries(1)?.nexthopsLength()).toBe(0);

        respond(bytes);
        const shown = await route.showFIB({ name });
        const request = decodeShowFIBRequest(sent('ShowFIB'));
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe(name);
        expect([...shown.entries]).toEqual(entries);
        expect(shown.hosts).toEqual(hosts);
    });

    it('passes the requested address family and rejects a truncated reply', async () => {
        respond(Uint8Array.of(0));
        await expect(route.showFIB({ name: 'route0', ipv6_only: true })).rejects.toThrow();
        const request = decodeShowFIBRequest(sent('ShowFIB'));
        expect([request.ipv4Only(), request.ipv6Only()]).toEqual([false, true]);
    });

    it('refuses an invalid host before replacing the table', async () => {
        const fetch = vi.fn();
        vi.stubGlobal('fetch', fetch);
        await expect(route.updateFIB({
            module_name: 'route0', hosts: [{ address: '10.0.0.1', nexthop: { src_mac: 'bogus' } }],
        })).rejects.toThrow('Invalid MAC address');
        expect(fetch).not.toHaveBeenCalled();
    });
});
