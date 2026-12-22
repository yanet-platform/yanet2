import { describe, it, expect } from 'vitest';
import { draftToRule, ruleToDraft, expandRule } from './hooks';
import { emptyDraft } from './types';
import type { Rule } from '@yanet/core/api/acl';
import { RuleKind, FragmentKind } from '@yanet/core/api/acl';

const ip: Rule = {
    kind: RuleKind.RULE_KIND_L4,
    vlan_ranges: [{ from: 0, to: 4095 }],
    sources4: ['10.0.0.0/8'],
    destinations4: ['0.0.0.0/0'],
};

describe('explicit ACL conditions', () => {
    it('requires VLANs even for L2 and accepts an empty device list', () => {
        const rule = { kind: RuleKind.RULE_KIND_L2 };
        expect(expandRule(rule).isDead).toBe(true);
        expect(expandRule({ ...rule, vlan_ranges: ip.vlan_ranges }).isDead).toBe(false);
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

    it('requires a protocol only on L4', () => {
        expect(expandRule(ip).isDead).toBe(true);
        expect(expandRule({ ...ip, kind: RuleKind.RULE_KIND_L3 }).isDead).toBe(false);
    });

    it('keeps empty ports on save and excludes only port-dependent alternatives', () => {
        const udp = { ...ip, proto_ranges: [{ from: 4352, to: 4607 }] };
        const saved = draftToRule(ruleToDraft(udp));
        expect(saved.src_port_ranges).toEqual([]);
        expect(saved.dst_port_ranges).toEqual([]);
        expect(expandRule(saved).isDeadPorts).toBe(true);
        const gre = { from: 47 << 8, to: (47 << 8) + 255 };
        expect(expandRule({ ...udp, proto_ranges: [...udp.proto_ranges, gre] }).isDead).toBe(false);
        expect(expandRule({ ...udp, proto_ranges: [{ from: 264, to: 264 }] }).isDead).toBe(false);
    });

    it('ignores ports but requires the protocol for non-initial fragments', () => {
        const fragment = { kind: FragmentKind.FRAGMENT_KIND_FRAG };
        expect(expandRule({ ...ip, fragment }).isDead).toBe(true);
        const rule = { ...ip, fragment, proto_ranges: [{ from: 4353, to: 4353 }] };
        expect(expandRule(rule).isDead).toBe(false);
        expect(draftToRule(ruleToDraft(rule)).fragment).toEqual(fragment);
    });

    it('submits only the fields selected by the drawer kind', () => {
        const draft = emptyDraft();
        expect(draftToRule(draft).src_port_ranges).toEqual([{ from: 0, to: 65535 }]);
        draft.srcPortRaw = '';
        expect(draftToRule(draft).src_port_ranges).toEqual([]);
        draft.kind = RuleKind.RULE_KIND_L3;
        expect(draftToRule(draft)).toMatchObject({ proto_ranges: [], dst_port_ranges: [] });
        draft.kind = RuleKind.RULE_KIND_L2;
        expect(draftToRule(draft)).toMatchObject({ sources4: [], destinations6: [] });
    });
});

describe('port input validation', () => {
    it.each(['https', '443abc', '80, nope', '10-9', '65536', '1-2-3', '-1', ','])(
        'rejects %s instead of installing an unrestricted or partial range',
        raw => {
            const draft = emptyDraft();
            expect(() => draftToRule({ ...draft, srcPortRaw: raw })).toThrow('Invalid port range');
            expect(() => draftToRule({ ...draft, dstPortRaw: raw, kind: RuleKind.RULE_KIND_L4 }))
                .toThrow('Invalid port range');
        },
    );

    it('accepts a list with both boundary ports and a spaced range', () => {
        const rule = draftToRule({ ...emptyDraft(), dstPortRaw: '0, 80 - 90, 65535' });
        expect(rule.dst_port_ranges).toEqual([{ from: 0, to: 0 }, { from: 80, to: 90 }, { from: 65535, to: 65535 }]);
    });
});
