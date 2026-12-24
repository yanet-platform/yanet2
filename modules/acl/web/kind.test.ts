import { describe, it, expect } from 'vitest';
import { draftToRule, ruleToDraft, expandRule } from './hooks';
import { emptyDraft } from './types';
import type { Rule } from '@yanet/core/api/acl';
import { RuleKind, FragmentKind } from '@yanet/core/api/acl';

const ip: Rule = {
    kind: RuleKind.RULE_KIND_L4,
    devices: [{ name: '*' }],
    sources4: ['10.0.0.0/8'],
    destinations4: ['0.0.0.0/0'],
};

describe('explicit ACL conditions', () => {
    it('L2 requires an explicit wildcard to match all devices', () => {
        const rule = { kind: RuleKind.RULE_KIND_L2 };
        expect(expandRule(rule).isDead).toBe(true);
        expect(expandRule({ ...rule, devices: [] }).isDead).toBe(true);
        expect(expandRule({ ...rule, devices: [{ name: '*' }] }).isDead).toBe(false);
    });

    it('keeps invalid empty names visible for correction', () => {
        const rule = { kind: RuleKind.RULE_KIND_L2, devices: [{ name: '' }] };
        expect(expandRule(rule).isDead).toBe(false);
        expect(draftToRule(ruleToDraft(rule)).devices).toEqual(rule.devices);
    });

    it.each([RuleKind.RULE_KIND_L3, RuleKind.RULE_KIND_L4])(
        'does not complete mismatched network pairs for kind %i',
        kind => {
            const rule = { ...ip, kind, destinations4: [], destinations6: ['2001:db8::/32'] };
            expect(expandRule(rule).isDeadIp).toBe(true);
            expect(draftToRule(ruleToDraft(rule))).toMatchObject(rule);
            expect(expandRule({ ...rule, sources6: ['::/0'] }).isDeadIp).toBe(false);
        },
    );

    it('requires a protocol on both IP layers', () => {
        expect(expandRule(ip).isDead).toBe(true);
        expect(expandRule({ ...ip, kind: RuleKind.RULE_KIND_L3 }).isDead).toBe(true);
    });

    it('keeps empty ports on save and excludes only port-dependent alternatives', () => {
        const udp = { ...ip, transports: [{ udp: {} }] };
        const saved = draftToRule(ruleToDraft(udp));
        expect(saved.src_port_ranges).toEqual([]);
        expect(saved.dst_port_ranges).toEqual([]);
        expect(expandRule(saved).isDeadPorts).toBe(true);
        expect(expandRule({ ...udp, transports: [...udp.transports, { icmp: {} }] }).isDead).toBe(false);
        expect(expandRule({ ...udp, transports: [{ icmp: { types: {} } }] }).isDead).toBe(true);
        const transports = [{ tcp: { syn: true, ack: false } }, { icmpv6: { types: { values: [128] } } }];
        expect(draftToRule(ruleToDraft({ ...ip, transports })).transports).toEqual(transports);
    });

    it('ignores ports but requires the protocol for non-initial fragments', () => {
        const fragment = { kind: FragmentKind.FRAGMENT_KIND_FRAG };
        expect(expandRule({ ...ip, kind: RuleKind.RULE_KIND_L3, fragment }).isDead).toBe(true);
        const rule = { ...ip, kind: RuleKind.RULE_KIND_L3, fragment, proto_ranges: [{ from: 17, to: 17 }] };
        expect(expandRule(rule).isDead).toBe(false);
        expect(draftToRule(ruleToDraft(rule)).fragment).toEqual(fragment);
    });

    it('distinguishes wildcard ICMP types from an empty set', () => {
        const transports = [{ icmp: {} }, { icmpv6: { types: { values: [] } } }];
        const draft = ruleToDraft({ ...ip, transports });
        expect(draftToRule(draft).transports).toEqual(transports);
        draft.transports = [{ protocol: 'icmp', types: '1,256' }];
        expect(() => draftToRule(draft)).toThrow('Invalid ICMP types');
    });

    it('submits only the fields selected by the drawer kind', () => {
        const draft = emptyDraft();
        draft.kind = RuleKind.RULE_KIND_L4;
        expect(draftToRule(draft).src_port_ranges).toEqual([{ from: 0, to: 65535 }]);
        draft.srcPortRaw = '';
        expect(draftToRule(draft).src_port_ranges).toEqual([]);
        draft.kind = RuleKind.RULE_KIND_L3;
        expect(draftToRule(draft)).toMatchObject({ proto_ranges: [{ from: 0, to: 255 }], dst_port_ranges: [] });
        draft.kind = RuleKind.RULE_KIND_L2;
        expect(draftToRule(draft)).toMatchObject({ sources4: [], destinations6: [] });
    });
});

describe('port input validation', () => {
    it.each(['https', '443abc', '80, nope', '10-9', '65536', '1-2-3', '-1', ','])(
        'rejects %s instead of installing an unrestricted or partial range',
        raw => {
            const draft = emptyDraft();
            draft.kind = RuleKind.RULE_KIND_L4;
            expect(() => draftToRule({ ...draft, srcPortRaw: raw })).toThrow('Invalid port range');
            expect(() => draftToRule({ ...draft, dstPortRaw: raw, kind: RuleKind.RULE_KIND_L4 }))
                .toThrow('Invalid port range');
        },
    );

    it('accepts a list with both boundary ports and a spaced range', () => {
        const rule = draftToRule({ ...emptyDraft(), kind: RuleKind.RULE_KIND_L4, dstPortRaw: '0, 80 - 90, 65535' });
        expect(rule.dst_port_ranges).toEqual([{ from: 0, to: 0 }, { from: 80, to: 90 }, { from: 65535, to: 65535 }]);
    });
});
