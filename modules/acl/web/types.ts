import type { Rule, ActionKind, RuleKind, Fragment } from '@yanet/core/api/acl';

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
    /**
     * The edited rule was loaded with an empty port side: a side the
     * edit leaves blank stays empty - matches nothing - instead of
     * taking the blank-field wildcard, so saving an innocent edit
     * cannot activate a dead rule.
     */
    loadedEmptyPorts: boolean;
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
    kind: undefined,
    fragment: undefined,
    loadedEmptyPorts: false,
    sourceCidrs: ['0.0.0.0/0', '::/0'],
    dstCidrs: ['0.0.0.0/0', '::/0'],
    srcPortRaw: '',
    dstPortRaw: '',
    protoRaw: '0-65535',
    vlanRaw: '',
    deviceNames: [],
    counter: '',
    actions: [],
});
