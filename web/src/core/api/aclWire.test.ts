import { describe, expect, it } from 'vitest';
import { decodeShowConfigResponse, decodeUpdateConfigRequest } from '@yanet/flatbuffers/acl';
import { ActionKind, RuleKind, type Rule } from './acl';
import { encodeUpdate, readRule } from './aclWire';

describe('ACL FlatBuffers', () => {
    it('reads the update as a snapshot with explicit false flags, empty ICMP types and a full IPv6 mask', () => {
        const rules: Rule[] = [
            {
                kind: RuleKind.RULE_KIND_L4,
                actions: [{ kind: ActionKind.ACTION_KIND_COUNT }, { kind: ActionKind.ACTION_KIND_PASS }],
                counter: 'web',
                devices: [{ name: 'port0' }],
                sources4: ['203.0.113.0/24'],
                destinations4: ['0.0.0.0/0'],
                sources6: ['f001:db8:0:0:abcd::/ffff:ffff:0:0:ffff::'],
                destinations6: ['::/0'],
                transports: [
                    { tcp: { fin: false, syn: true, ack: false, cwr: true } }, { udp: {} },
                    { icmp: { types: { values: [] } } }, { icmpv6: {} }, { icmpv6: { types: { values: [0, 255] } } },
                ],
                src_port_ranges: [{ from: 0, to: 65535 }],
                dst_port_ranges: [{ from: 443, to: 443 }],
            },
            {
                kind: RuleKind.RULE_KIND_L3,
                fragment: { kind: 0 },
                proto_ranges: [{ from: 17, to: 255 }],
                actions: [{ kind: ActionKind.ACTION_KIND_DENY }],
            },
        ];
        const bytes = encodeUpdate({ name: 'edge', rules, fwtable_name_v4: 'four', fwtable_name_v6: 'six' });
        const response = decodeShowConfigResponse(bytes);
        expect(response.name()).toBe('edge');
        expect(response.fwtableNameV4()).toBe('four');
        expect(response.fwtableNameV6()).toBe('six');
        expect(response.rulesLength()).toBe(2);
        expect(readRule(response.rules(0)!)).toMatchObject(rules[0]);
        expect(readRule(response.rules(0)!).transports).toEqual(rules[0].transports);
        expect(readRule(response.rules(1)!)).toMatchObject(rules[1]);
    });

    it('shares whole ordered network lists across sides and keeps order and repetitions significant', () => {
        const a = '192.0.2.0/24';
        const b = '198.51.100.0/24';
        const request = decodeUpdateConfigRequest(encodeUpdate({ name: 'edge', rules: [
            { sources4: [a, b, a], destinations4: [b, a, a], sources6: ['::/0'] },
            { destinations4: [a, b, a], sources4: [a, b], destinations6: ['::/::'] },
        ] }));
        const first = request.rules(0)!;
        const second = request.rules(1)!;
        expect(first.sources4(0)!.bb_pos).toBe(second.destinations4(0)!.bb_pos);
        expect(first.sources6(0)!.bb_pos).toBe(second.destinations6(0)!.bb_pos);
        expect(first.sources4(0)!.bb_pos).not.toBe(first.destinations4(0)!.bb_pos);
        expect(first.sources4(0)!.bb_pos).not.toBe(second.sources4(0)!.bb_pos);
        expect(readRule(first).sources4).toEqual([a, b, a]);
    });

    it.each(['::/0', '192.0.2.1/33', '192.0.2.1/::', '192.0.2.1/1/2'])(
        'rejects %s in an IPv4 network list',
        network => {
            expect(() => encodeUpdate({ rules: [{ sources4: [network] }] })).toThrow('Invalid network');
        },
    );

    it.each([-1, 0.5, 2 ** 32, NaN])('refuses to truncate %s to a different protocol number', value => {
        expect(() => encodeUpdate({ rules: [{ proto_ranges: [{ from: value }] }] })).toThrow('Invalid ACL integer');
    });
});
