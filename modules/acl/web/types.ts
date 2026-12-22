import { type Rule, type ActionKind, RuleKind, type Fragment } from '@yanet/core/api/acl';

export type { Rule, ActionKind, RuleKind, Fragment };

/** Display item produced by rulesToNgItems — one per rule in the draft. */
export interface RuleItem {
    /** Stable unique ID (from the server-assigned rule ID). */
    id: string;
    /** Zero-based position in the rule array. */
    index: number;
    /** Raw wire-format rule. */
    rule: Rule;
    /** Counter name (empty string when unset). */
    counter: string;
    /** Lowercased substring-search index: counter + decoded CIDRs + device names. */
    searchText: string;
}

/** Mutable draft state for the rule drawer form. */
export interface RuleDraft {
    /** The declared kind of the edited rule, carried through the edit. */
    kind: RuleKind | undefined;
    /** The fragment condition of the edited rule, carried through the edit. */
    fragment: Fragment | undefined;
    sourceCidrs: string[];
    dstCidrs: string[];
    srcPortRaw: string;
    dstPortRaw: string;
    protoRaw: string;
    vlanRaw: string;
    deviceNames: string[];
    counter: string;
    actions: ActionKind[];
}

export const emptyDraft = (): RuleDraft => ({
    kind: RuleKind.RULE_KIND_L4,
    fragment: undefined,
    sourceCidrs: ['0.0.0.0/0', '::/0'],
    dstCidrs: ['0.0.0.0/0', '::/0'],
    srcPortRaw: '0-65535',
    dstPortRaw: '0-65535',
    protoRaw: '0-65535',
    vlanRaw: '0-4095',
    deviceNames: [],
    counter: '',
    actions: [],
});
