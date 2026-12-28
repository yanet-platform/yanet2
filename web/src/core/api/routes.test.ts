// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fb from '@yanet/flatbuffers/modules/route/controlplane/routefb/v1';
import { decodeListConfigsRequest, decodeShowFIBRequest, decodeUpdateFIBRequest } from '@yanet/flatbuffers/route';
import * as rib from '@yanet/flatbuffers/operators/route/operatorfb/v1';
import * as ribCodec from '@yanet/flatbuffers/rib';
import { ipAddressToString, ipPrefixToString, writeIPAddress, writeIPPrefix } from './address';
import { setApiBase } from './client';
import { decodeString } from './fb';
import { route, routeOperator, RouteSourceID } from './routes';

/** Serve a binary RPC response through the actual HTTP client. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

/** Inspect the outgoing bytes at the matching route service endpoint. */
const sent = (method: string, service = 'modules.route.controlplane.routefb.v1.RouteService'): Uint8Array => {
    const [path, options] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe('/api/' + service + '/' + method);
    expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
    return options?.body as Uint8Array;
};

afterEach(() => {
    setApiBase('');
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

describe('Route operator', () => {
    const service = 'operators.route.operatorfb.v1.RouteService';

    it('keeps a same-origin route edit on the original gateway after switching to a remote one', async () => {
        const options = { baseUrl: '' };
        const request = { name: 'rib0', prefix: '192.0.2.0/24', source_id: RouteSourceID.STATIC };
        const deleted = new Builder();
        deleted.finish(rib.DeleteRouteResponse.createDeleteRouteResponse(deleted));
        respond(deleted.asUint8Array());
        await route.deleteRoute({ ...request, nexthop_addrs: ['192.0.2.1'] }, options);
        sent('DeleteRoute', service);

        setApiBase('https://second');
        const inserted = new Builder();
        inserted.finish(rib.InsertRouteResponse.createInsertRouteResponse(inserted));
        respond(inserted.asUint8Array());
        await route.insertRoute({ ...request, nexthop_addrs: ['192.0.2.2'] }, options);
        sent('InsertRoute', service);
    });

    it('lists operator configurations separately from module configurations', async () => {
        const builder = new Builder();
        const names = rib.ListConfigsResponse.createConfigsVector(builder, [builder.createString('rib0')]);
        builder.finish(rib.ListConfigsResponse.createListConfigsResponse(builder, names));
        respond(builder.asUint8Array());
        expect(await routeOperator.listConfigs()).toEqual({ configs: ['rib0'] });
        ribCodec.decodeListConfigsRequest(sent('ListConfigs', service));
    });

    it('sends ECMP next hops in order and masks the inserted network', async () => {
        const builder = new Builder();
        builder.finish(rib.InsertRouteResponse.createInsertRouteResponse(builder));
        respond(builder.asUint8Array());
        const hops = ['192.0.2.1', '192.0.2.2'];
        await route.insertRoute({
            name: 'rib0', prefix: '192.0.2.129/24', nexthop_addrs: hops, source_id: RouteSourceID.STATIC, do_flush: true,
        });
        const request = ribCodec.decodeInsertRouteRequest(sent('InsertRoute', service));
        expect(request.name()).toBe('rib0');
        expect(ipPrefixToString(request.prefix()!)).toBe('192.0.2.0/24');
        expect([request.doFlush(), request.sourceId()]).toEqual([true, RouteSourceID.STATIC]);
        expect(Array.from({ length: request.nexthopAddrsLength() }, (_, idx) =>
            ipAddressToString(request.nexthopAddrs(idx)!))).toEqual(hops);
    });

    it('keeps mapped addresses in the IPv6 family when deleting without a flush', async () => {
        const builder = new Builder();
        builder.finish(rib.DeleteRouteResponse.createDeleteRouteResponse(builder));
        respond(builder.asUint8Array());
        await route.deleteRoute({
            name: 'rib0', prefix: '::ffff:192.0.2.7/120', nexthop_addrs: ['::1'], source_id: RouteSourceID.BIRD,
        });
        const request = ribCodec.decodeDeleteRouteRequest(sent('DeleteRoute', service));
        expect(request.prefix()?.v4()).toBeNull();
        expect(ipPrefixToString(request.prefix()!)).toBe('::ffff:192.0.2.0/120');
        expect(ipAddressToString(request.nexthopAddrs(0)!)).toBe('::1');
        expect([request.doFlush(), request.sourceId()]).toEqual([false, RouteSourceID.BIRD]);
    });

    it('reads the matched prefix, path attributes and full route distinguisher', async () => {
        const builder = new Builder();
        const prefix = writeIPPrefix(builder, '2001:db8::/32');
        const hop = writeIPAddress(builder, 'fe80::1');
        const rd = 0xff00000000000001n;
        rib.Route.startLargeCommunitiesVector(builder, 1);
        rib.LargeCommunity.createLargeCommunity(builder, 64512, 8, 9);
        const communities = builder.endVector();
        rib.Route.startRoute(builder);
        rib.Route.addPrefix(builder, prefix);
        rib.Route.addNextHop(builder, hop);
        rib.Route.addSource(builder, RouteSourceID.BIRD);
        rib.Route.addRouteDistinguisher(builder, rd);
        rib.Route.addLargeCommunities(builder, communities);
        rib.Route.addIsBest(builder, true);
        const routes = rib.LookupRouteResponse.createRoutesVector(builder, [rib.Route.endRoute(builder)]);
        rib.LookupRouteResponse.startLookupRouteResponse(builder);
        rib.LookupRouteResponse.addPrefix(builder, prefix);
        rib.LookupRouteResponse.addRoutes(builder, routes);
        builder.finish(rib.LookupRouteResponse.endLookupRouteResponse(builder));
        respond(builder.asUint8Array());
        const response = await route.lookupRoute({ name: 'rib0', ip_addr: '2001:db8::1' });
        const request = ribCodec.decodeLookupRouteRequest(sent('LookupRoute', service));
        expect(ipAddressToString(request.ipAddr()!)).toBe('2001:db8::1');
        expect(response).toMatchObject({
            prefix: '2001:db8::/32',
            routes: [{
                prefix: '2001:db8::/32', next_hop: 'fe80::1', source: RouteSourceID.BIRD,
                is_best: true, route_distinguisher: rd,
                large_communities: [{ global_administrator: 64512, local_data_part1: 8, local_data_part2: 9 }],
            }],
        });
    });

    it('selects the address family and rejects a truncated reply', async () => {
        respond(Uint8Array.of(0));
        await expect(route.showRoutes({ name: 'rib0', ipv4_only: true })).rejects.toThrow();
        const request = ribCodec.decodeShowRoutesRequest(sent('ShowRoutes', service));
        expect([request.name(), request.ipv4Only(), request.ipv6Only()]).toEqual(['rib0', true, false]);
    });

    it('rejects invalid networks before sending an update', async () => {
        const fetch = vi.fn();
        vi.stubGlobal('fetch', fetch);
        await expect(route.insertRoute({ prefix: '192.0.2.0/33' })).rejects.toThrow('Invalid IP prefix');
        expect(fetch).not.toHaveBeenCalled();
    });
});
