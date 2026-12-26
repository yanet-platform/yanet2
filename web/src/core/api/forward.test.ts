// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, it, expect, vi } from 'vitest';
import {
    decodeDeleteConfigRequest, decodeListConfigsRequest, decodeShowConfigRequest, decodeUpdateConfigRequest,
} from '@yanet/flatbuffers/forward';
import * as fb from '@yanet/flatbuffers/modules/forward/controlplane/forwardfb/v1';
import { decodeString } from './fb';
import { forward, ForwardMode, parseForwardMode } from './forward';

describe('Forward mode display', () => {
    it('passes a named mode through unchanged', () => {
        expect(parseForwardMode(ForwardMode.OUT)).toBe(ForwardMode.OUT);
    });

    it('maps a declared number to its name', () => {
        expect(parseForwardMode(1)).toBe(ForwardMode.IN);
        expect(parseForwardMode(2)).toBe(ForwardMode.OUT);
    });

    it('reads an undeclared number and an absent mode as NONE', () => {
        expect(parseForwardMode(7)).toBe(ForwardMode.NONE);
        expect(parseForwardMode(undefined)).toBe(ForwardMode.NONE);
    });

    it('reads a name this build does not declare as NONE', () => {
        expect(parseForwardMode('LOOPBACK' as ForwardMode)).toBe(ForwardMode.NONE);
    });
});

/** Serve one binary response at the HTTP boundary. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

/** Return the body after checking the RPC path and binary media type. */
const sent = (method: string): Uint8Array => {
    const [path, options] = vi.mocked(fetch).mock.calls[0];
    expect(path).toBe('/api/modules.forward.controlplane.forwardfb.v1.ForwardService/' + method);
    expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
    return options?.body as Uint8Array;
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Forward configurations', () => {
    it('sends and reads ordered rules with duplicate addresses and both halves of an IPv6 mask', async () => {
        const builder = new Builder();
        builder.finish(fb.UpdateConfigResponse.createUpdateConfigResponse(builder));
        respond(builder.asUint8Array());
        const name = '\uFEFFedge';
        const first = {
            action: { target: '\uFEFFport1', mode: ForwardMode.IN, counter: '\uFEFFhits' },
            devices: [{ name: '\uFEFFport0' }, { name: 'port2' }],
            vlan_ranges: [{ from: 0, to: 10 }, { from: 100, to: 4095 }],
            sources4: ['203.0.113.0/24', '192.0.2.1/32', '203.0.113.0/24'],
            sources6: ['fedc:ba98:7654:0:abcd::/ffff:ffff:ffff:0:ffff::'],
            destinations4: ['0.0.0.0/0'],
            destinations6: ['::/0', '2001:db8::1/128'],
        };
        await forward.updateConfig({ name, rules: [first, { action: { mode: 2 } }] });
        const bytes = sent('UpdateConfig');
        const request = decodeUpdateConfigRequest(bytes);
        expect(decodeString(request.name(Encoding.UTF8_BYTES))).toBe(name);
        expect(request.rules(0)?.action()?.mode()).toBe(fb.ForwardMode.IN);
        expect(request.rules(0)?.sources6(0)?.addr()?.hi()).toBe(0xfedcba9876540000n);
        expect(request.rules(0)?.sources6(0)?.addr()?.lo()).toBe(0xabcd000000000000n);
        expect(request.rules(0)?.sources6(0)?.mask()?.lo()).toBe(0xffff000000000000n);
        respond(bytes);
        const shown = await forward.showConfig({ name });
        expect(decodeString(decodeShowConfigRequest(sent('ShowConfig')).name(Encoding.UTF8_BYTES))).toBe(name);
        expect(shown.name).toBe(name);
        expect(shown.rules).toHaveLength(2);
        expect(shown.rules?.[0]).toEqual(first);
        expect(shown.rules?.[1].action).toEqual({ mode: ForwardMode.OUT, target: '', counter: '' });
    });

    it('preserves configuration names on list and delete', async () => {
        const builder = new Builder();
        const names = ['edge', '\uFEFFuplink'];
        const configs = fb.ListConfigsResponse.createConfigsVector(builder, names.map(name => builder.createString(name)));
        builder.finish(fb.ListConfigsResponse.createListConfigsResponse(builder, configs));
        respond(builder.asUint8Array());
        expect(await forward.listConfigs()).toEqual({ configs: names });
        decodeListConfigsRequest(sent('ListConfigs'));

        const reply = new Builder();
        reply.finish(fb.DeleteConfigResponse.createDeleteConfigResponse(reply));
        respond(reply.asUint8Array());
        await forward.deleteConfig({ name: names[1] });
        expect(decodeString(decodeDeleteConfigRequest(sent('DeleteConfig')).name(Encoding.UTF8_BYTES))).toBe(names[1]);
    });

    it.each([
        { action: { mode: -1 } },
        { action: { mode: 2 ** 32 + 1 } },
        { action: {}, vlan_ranges: [{ from: 2 ** 32 }] },
        { action: {}, vlan_ranges: [{ to: 4096 }] },
        { action: {}, sources4: ['::/0'] },
        { action: {}, destinations6: ['::/129'] },
    ])('refuses invalid rule %j before publishing', async rule => {
        vi.stubGlobal('fetch', vi.fn());
        await expect(forward.updateConfig({ rules: [rule] })).rejects.toThrow('Invalid');
        expect(fetch).not.toHaveBeenCalled();
    });

    it('rejects a truncated reply before exposing rule fields', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(forward.showConfig({ name: 'edge' })).rejects.toThrow('Invalid FlatBuffers');
    });
});
