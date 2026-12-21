import type { Rule, PortRange, VlanRange, ProtoRange, Action } from '@yanet/core/api/acl';
import { ActionKind, ABSENT_ANY_KINDS, isFragmentFrag, RuleKind } from '@yanet/core/api/acl';
import { formatRange } from '@yanet/core/utils';
import type { RuleDraft, RuleItem } from './types';
import { parseRangesRaw, parseProtoRangesRaw, partitionCidrsToTyped } from './parseHelpers';
export { parseRangesRaw, parseProtoRangesRaw } from './parseHelpers';

/**
 * Normalize a wire-shape Action.kind into a concrete ActionKind.
 *
 * proto3 omits default-value (0) fields from JSON, so a PASS action
 * arrives as `{}` with kind=undefined. Treat undefined as PASS, not
 * a missing action.
 */
export const normalizeActionKind = (kind: ActionKind | undefined): ActionKind =>
    kind ?? ActionKind.ACTION_KIND_PASS;

/** Returns true when port ranges cover the full 0-65535 domain. */
const coversAllPorts = (ranges: PortRange[]): boolean => {
    if (ranges.length === 0) return true;
    return ranges.some(r => (r.from ?? 0) === 0 && (r.to ?? 0) >= 65535);
};

/** Returns true when proto ranges cover the full 0-65535 encoded domain. */
const coversAllProtos = (ranges: ProtoRange[]): boolean => {
    if (ranges.length === 0) return false;
    return ranges.some(r => (r.from ?? 0) === 0 && (r.to ?? 0) >= 65535);
};

/** Returns true when VLAN ranges cover the full 0-4095 domain. */
const coversAllVlans = (ranges: VlanRange[]): boolean => {
    if (ranges.length === 0) return true;
    return ranges.some(r => (r.from ?? 0) === 0 && (r.to ?? 0) >= 4095);
};

/**
 * Expand a Rule into its fully-formatted display shape.
 *
 * This is the expensive part: it formats all the range arrays into
 * human-readable strings. Call this inside a per-row useMemo or on drawer
 * open so only visible rows pay the cost.
 *
 * CIDRs are rendered verbatim — no sentinel collapsing. The classification
 * booleans (isL2, isDead, isDeadIp, isDeadProto) reflect the dataplane
 * semantics of newRuleset in modules/acl/controlplane/aclshm/build.go:
 * - isL2: no IP entries on either side — rule fires on L2 frames only.
 * - isDeadIp: asymmetric src/dst IP families — no family matched on both sides.
 * - isDeadProto: IP rule with an empty proto_ranges array — matches no traffic.
 * - isDead: isDeadIp || isDeadProto.
 * - isEmptySrc: sourceCidrs.length === 0 (no IP match on sources side).
 */
export const expandRule = (rule: Rule): {
    sourceCidrs: string[];
    isEmptySrc: boolean;
    dstCidrs: string[];
    srcPortRanges: string[];
    isAnySrcPort: boolean;
    dstPortRanges: string[];
    isAnyDstPort: boolean;
    protoRanges: string[];
    isAnyProto: boolean;
    vlanRanges: string[];
    isAnyVlan: boolean;
    deviceNames: string[];
    isL2: boolean;
    isDeadIp: boolean;
    isDeadProto: boolean;
    isDeadPorts: boolean;
    isDead: boolean;
} => {
    const sources4 = rule.sources4 ?? [];
    const sources6 = rule.sources6 ?? [];
    const destinations4 = rule.destinations4 ?? [];
    const destinations6 = rule.destinations6 ?? [];

    const sourceCidrs = [...sources4, ...sources6];
    const dstCidrs = [...destinations4, ...destinations6];

    const srcPortRanges = (rule.src_port_ranges ?? []).map(formatRange);
    const dstPortRanges = (rule.dst_port_ranges ?? []).map(formatRange);
    const protoRanges = (rule.proto_ranges ?? []).map(formatRange);
    const vlanRanges = (rule.vlan_ranges ?? []).map(formatRange);
    const deviceNames = (rule.devices ?? []).map(d => d.name ?? '').filter(Boolean);

    const v4SrcCount = sources4.length;
    const v6SrcCount = sources6.length;
    const v4DstCount = destinations4.length;
    const v6DstCount = destinations6.length;

    // A declared kind fills the absent conditions of the rule with the
    // wildcards: a family participates when either of its sides is
    // authored, and the absent protocols and ports are unrestricted.
    const absentAny = ABSENT_ANY_KINDS.has(rule.kind ?? RuleKind.RULE_KIND_UNSPECIFIED);
    const hasIP4 = absentAny ? v4SrcCount > 0 || v4DstCount > 0 : v4SrcCount > 0 && v4DstCount > 0;
    const hasIP6 = absentAny ? v6SrcCount > 0 || v6DstCount > 0 : v6SrcCount > 0 && v6DstCount > 0;
    const isL2 = rule.kind === RuleKind.RULE_KIND_L2 ||
        (v4SrcCount === 0 && v4DstCount === 0 && v6SrcCount === 0 && v6DstCount === 0);
    // isDeadIp: asymmetric src/dst IP families — no single family is matched on both sides.
    const isDeadIp = !hasIP4 && !hasIP6 && !isL2;
    // isDeadProto: an IP rule with an empty proto_ranges array matches no traffic. The proto
    // compiler lacks the "count === 0 → full range" fallback that ports/vlans/devices have.
    const isDeadProto = !isL2 && !absentAny && (rule.proto_ranges?.length ?? 0) === 0;
    // isDeadPorts: an IP rule of an unspecified kind with an empty port side matches no
    // traffic — every path of it resolves through the ports or requires the unrestricted
    // ones, and only a declared kind spells the absent side the wildcard. A fragment
    // rule resolves through the plain path outright: its ports are not defined for a
    // non-initial fragment and never restrict it.
    const isFrag = isFragmentFrag(rule.fragment);
    const isDeadPorts = !isL2 && !absentAny && !isFrag &&
        ((rule.src_port_ranges?.length ?? 0) === 0 || (rule.dst_port_ranges?.length ?? 0) === 0);
    const isDead = isDeadIp || isDeadProto || isDeadPorts;

    return {
        sourceCidrs,
        isEmptySrc: sourceCidrs.length === 0,
        dstCidrs,
        srcPortRanges,
        isAnySrcPort: coversAllPorts(rule.src_port_ranges ?? []) ||
            ((absentAny || isFrag) && (rule.src_port_ranges ?? []).length === 0),
        dstPortRanges,
        isAnyDstPort: coversAllPorts(rule.dst_port_ranges ?? []) ||
            ((absentAny || isFrag) && (rule.dst_port_ranges ?? []).length === 0),
        protoRanges,
        isAnyProto: coversAllProtos(rule.proto_ranges ?? []) || (absentAny && (rule.proto_ranges ?? []).length === 0),
        vlanRanges,
        isAnyVlan: coversAllVlans(rule.vlan_ranges ?? []),
        deviceNames,
        isL2,
        isDeadIp,
        isDeadProto,
        isDeadPorts,
        isDead,
    };
};

/**
 * Return a human-readable tooltip string explaining why a rule is dead.
 *
 * Both isDeadIp and isDeadProto may be true simultaneously; when they are,
 * a combined message is returned. Returns an empty string if neither is true.
 */
export const deadReasonText = (expanded: { isDeadIp: boolean; isDeadProto: boolean; isDeadPorts?: boolean }): string => {
    const { isDeadIp, isDeadProto } = expanded;
    if (isDeadIp && isDeadProto) {
        return "IP sources/destinations don't match and protocol filter is empty — rule matches no packets";
    }
    if (isDeadIp) {
        return "IP sources/destinations don't match — rule matches no packets";
    }
    if (isDeadProto) {
        return 'Protocol filter is empty — rule matches no packets';
    }
    if (expanded.isDeadPorts) {
        return 'A port side is empty — rule matches no packets without a declared kind';
    }
    return '';
};

/**
 * Alias for expandRule — retained for call sites that use the longer name.
 *
 * Expands a wire-format Rule into its fully-decoded display shape.
 */
export const expandRuleItem = expandRule;

/**
 * Return the default counter name the dataplane assigns to a rule at position idx.
 *
 * The synthetic name is derived from the rule's CURRENT draft index. The dataplane
 * registers counters using the LAST COMMITTED index, so if the draft has reordered
 * rules, sparkline values may temporarily disconnect until the draft is committed.
 * This is accepted behaviour; no UI warning is shown.
 */
export const defaultCounterName = (idx: number): string => `rule ${idx}`;

/**
 * Return the counter name that the dataplane will actually use for this rule.
 *
 * If the rule has an explicit counter set, that name is returned verbatim.
 * Otherwise the synthetic default name derived from the rule's index is returned.
 */
export const effectiveCounterName = (rule: Rule, index: number): string =>
    rule.counter || defaultCounterName(index);

/** Convert a Rule array and stable ID array to RuleItem array for UI display. */
export const rulesToNgItems = (rules: Rule[], ids: string[]): RuleItem[] =>
    rules.map((rule, index) => {
        const expanded = expandRule(rule);
        const counter = rule.counter ?? '';
        const searchText = [
            counter,
            defaultCounterName(index),
            ...expanded.sourceCidrs,
            ...expanded.dstCidrs,
            ...expanded.deviceNames,
        ].join('\n').toLowerCase();
        return {
            id: ids[index] ?? `rule-${index}`,
            index,
            rule,
            counter,
            searchText,
        };
    });

/** Convert a RuleItem back to a RuleDraft for drawer editing. */
export const itemToDraft = (item: RuleItem): RuleDraft => ruleToDraft(item.rule);

/** Convert a ProtoRange wire object to the encoded-range string "A-B". */
export const protoRangeToStr = (r: ProtoRange): string => formatRange(r);

/**
 * Convert a RuleDraft to a wire Rule, carrying networks in the typed
 * lists and the declared kind of the edited rule through.
 *
 * A port side left blank is the explicit whole port domain: an empty
 * range list matches nothing, and only the kinds whose port conditions
 * must stay absent — l2 and l3, whose absent side the service expands
 * into the wildcard — keep the blank out of the rule.
 */
export const draftToRule = (draft: RuleDraft): Rule => {
    const actions: Action[] = draft.actions.map(kind => ({ kind }));
    const sources = partitionCidrsToTyped(draft.sourceCidrs);
    const destinations = partitionCidrsToTyped(draft.dstCidrs);
    const blankPort = (): PortRange[] =>
        draft.kind === RuleKind.RULE_KIND_L2 || draft.kind === RuleKind.RULE_KIND_L3 || draft.loadedEmptyPorts
            ? []
            : [{ from: 0, to: 65535 }];
    const portRanges = (raw: string): PortRange[] => {
        const ranges = parseRangesRaw(raw);
        return ranges.length > 0 ? ranges : blankPort();
    };
    return {
        kind: draft.kind,
        fragment: draft.fragment,
        actions,
        counter: draft.counter || undefined,
        devices: draft.deviceNames.map(name => ({ name })),
        vlan_ranges: parseRangesRaw(draft.vlanRaw),
        sources4: sources.v4,
        sources6: sources.v6,
        destinations4: destinations.v4,
        destinations6: destinations.v6,
        proto_ranges: parseProtoRangesRaw(draft.protoRaw),
        src_port_ranges: portRanges(draft.srcPortRaw),
        dst_port_ranges: portRanges(draft.dstPortRaw),
    };
};

/** Convert a Rule to a RuleDraft for drawer editing. */
export const ruleToDraft = (rule: Rule): RuleDraft => {
    const expanded = expandRule(rule);
    return {
        kind: rule.kind,
        fragment: rule.fragment,
        loadedEmptyPorts:
            (rule.src_port_ranges?.length ?? 0) === 0 || (rule.dst_port_ranges?.length ?? 0) === 0,
        sourceCidrs: [...expanded.sourceCidrs],
        dstCidrs: [...expanded.dstCidrs],
        srcPortRaw: expanded.srcPortRanges.join(', '),
        dstPortRaw: expanded.dstPortRanges.join(', '),
        protoRaw: (rule.proto_ranges ?? []).map(protoRangeToStr).join(', '),
        vlanRaw: expanded.vlanRanges.join(', '),
        deviceNames: [...expanded.deviceNames],
        counter: rule.counter ?? '',
        actions: (rule.actions ?? []).map(a => normalizeActionKind(a.kind)),
    };
};
