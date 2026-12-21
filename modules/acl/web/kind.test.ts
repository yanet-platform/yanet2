import { describe, it, expect } from 'vitest';
import { draftToRule, ruleToDraft, expandRule } from './hooks';
import { emptyDraft } from './types';
import type { Rule } from '@yanet/core/api/acl';
import { RuleKind, FragmentKind } from '@yanet/core/api/acl';

describe('draftToRule spells blank port sides as the explicit wildcard', () => {
    it('fills both blank port sides with the whole port domain', () => {
        const draft = emptyDraft();
        draft.actions = [];
        const rule = draftToRule(draft);

        expect(rule.src_port_ranges).toEqual([{ from: 0, to: 65535 }]);
        expect(rule.dst_port_ranges).toEqual([{ from: 0, to: 65535 }]);
    });

    it('keeps authored port ranges as authored', () => {
        const draft = emptyDraft();
        draft.srcPortRaw = '53';
        const rule = draftToRule(draft);

        expect(rule.src_port_ranges).toEqual([{ from: 53, to: 53 }]);
        expect(rule.dst_port_ranges).toEqual([{ from: 0, to: 65535 }]);
    });

    it('keeps the blank sides out of the kinds whose ports must stay absent', () => {
        const l3 = emptyDraft();
        l3.kind = RuleKind.RULE_KIND_L3;
        expect(draftToRule(l3).src_port_ranges).toEqual([]);

        const l2 = emptyDraft();
        l2.kind = RuleKind.RULE_KIND_L2;
        expect(draftToRule(l2).dst_port_ranges).toEqual([]);
    });

    it('carries the declared kind of the edited rule through', () => {
        const draft = emptyDraft();
        draft.kind = RuleKind.RULE_KIND_L4;
        expect(draftToRule(draft).kind).toBe(RuleKind.RULE_KIND_L4);
    });
});

describe('ruleToDraft carries the declared kind', () => {
    it('round-trips the kind of a declared rule', () => {
        const rule: Rule = { kind: RuleKind.RULE_KIND_L3 };
        expect(ruleToDraft(rule).kind).toBe(RuleKind.RULE_KIND_L3);
        expect(ruleToDraft({}).kind).toBeUndefined();
    });
});

describe('the drawer preserves a loaded empty port side', () => {
    it('keeps the empty side empty through an edit, instead of activating the rule', () => {
        const dead: Rule = {
            sources4: ['10.0.0.0/8'],
            destinations4: ['192.0.2.0/24'],
            proto_ranges: [{ from: 1536, to: 1791 }],
            src_port_ranges: [],
        };
        const draft = ruleToDraft(dead);
        draft.counter = 'renamed';
        const saved = draftToRule(draft);
        expect(saved.src_port_ranges).toEqual([]);
        expect(expandRule(saved).isDeadPorts).toBe(true);
    });

    it('a new draft still spells a blank side as the wildcard', () => {
        const draft = emptyDraft();
        expect(draftToRule(draft).src_port_ranges).toEqual([{ from: 0, to: 65535 }]);
    });
});

describe('expandRule reads the declared kind', () => {
    const oneSided: Rule = {
        sources4: ['10.0.0.0/8'],
        proto_ranges: [{ from: 1536, to: 1791 }],
        src_port_ranges: [{ from: 0, to: 65535 }],
        dst_port_ranges: [{ from: 443, to: 443 }],
    };

    it('a declared kind keeps a one-sided family rule alive', () => {
        const expanded = expandRule({ ...oneSided, kind: RuleKind.RULE_KIND_L4 });
        expect(expanded.isDead).toBe(false);
        expect(expanded.isDeadIp).toBe(false);
        expect(expanded.isAnyDstPort).toBe(false);
    });

    it('an unspecified kind reads the one-sided rule as dead', () => {
        const expanded = expandRule(oneSided);
        expect(expanded.isDead).toBe(true);
        expect(expanded.isDeadIp).toBe(true);
    });

    it('an unspecified kind with an empty port side is dead, a declared kind is not', () => {
        const emptyPorts: Rule = {
            sources4: ['10.0.0.0/8'],
            destinations4: ['192.0.2.0/24'],
            proto_ranges: [{ from: 0, to: 65535 }],
        };
        expect(expandRule(emptyPorts).isDeadPorts).toBe(true);
        expect(expandRule({ ...emptyPorts, kind: RuleKind.RULE_KIND_L3 }).isDead).toBe(false);
        expect(expandRule({ ...emptyPorts, kind: RuleKind.RULE_KIND_L3 }).isAnySrcPort).toBe(true);
    });

    it('a fragment rule with an empty port side stays alive: its ports never restrict it', () => {
        const frag: Rule = {
            sources4: ['10.0.0.0/8'],
            destinations4: ['192.0.2.0/24'],
            proto_ranges: [{ from: 0, to: 65535 }],
            fragment: { kind: FragmentKind.FRAGMENT_KIND_FRAG },
        };
        const expanded = expandRule(frag);
        expect(expanded.isDead).toBe(false);
        expect(expanded.isDeadPorts).toBe(false);
        expect(expanded.isAnySrcPort).toBe(true);

        const wholeByte = expandRule({ ...frag, fragment: { kind: 2 } });
        expect(wholeByte.isDeadPorts).toBe(false);
    });

    it('the fragment condition of an edited rule carries through the drawer', () => {
        const draft = ruleToDraft({ fragment: { kind: FragmentKind.FRAGMENT_KIND_FRAG } });
        expect(draftToRule(draft).fragment).toEqual({ kind: FragmentKind.FRAGMENT_KIND_FRAG });
    });

    it('a declared kind with absent protocols reads them as any', () => {
        const expanded = expandRule({ kind: RuleKind.RULE_KIND_L4, sources4: ['10.0.0.0/8'] });
        expect(expanded.isAnyProto).toBe(true);
    });

    it('a declared l2 rule is layer two regardless of its conditions', () => {
        const expanded = expandRule({ kind: RuleKind.RULE_KIND_L2 });
        expect(expanded.isL2).toBe(true);
        expect(expanded.isDead).toBe(false);
    });
});
