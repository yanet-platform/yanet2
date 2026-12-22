import type { Rule, PortRange, VlanRange, ProtoRange, Action } from '@yanet/core/api/acl';
import { ActionKind, isFragmentFrag, RuleKind } from '@yanet/core/api/acl';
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
    return ranges.some(r => (r.from ?? 0) === 0 && (r.to ?? 0) >= 65535);
};

/** Returns true when proto ranges cover the full 0-65535 encoded domain. */
const coversAllProtos = (ranges: ProtoRange[]): boolean => {
    if (ranges.length === 0) return false;
    return ranges.some(r => (r.from ?? 0) === 0 && (r.to ?? 0) >= 65535);
};

/** Returns true when VLAN ranges cover the full 0-4095 domain. */
const coversAllVlans = (ranges: VlanRange[]): boolean => {
    if (ranges.length === 0) return false;
    return ranges.some(r => (r.from ?? 0) === 0 && (r.to ?? 0) >= 4095);
};

/**
 * Expand a Rule into its fully-formatted display shape.
 *
 * This is the expensive part: it formats all the range arrays into
 * human-readable strings. Call this inside a per-row useMemo or on drawer
 * open so only visible rows pay the cost.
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
    isDeadVlan: boolean;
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

    const isL2 = rule.kind === RuleKind.RULE_KIND_L2;
    const isL4 = rule.kind === RuleKind.RULE_KIND_L4;
    const isDeadVlan = vlanRanges.length === 0;
    const isDeadIp = !isL2 && !(sources4.length && destinations4.length) &&
        !(sources6.length && destinations6.length);
    const isFrag = isFragmentFrag(rule.fragment);
    const missingPorts = !srcPortRanges.length || !dstPortRanges.length;
    let hasPorts = false;
    let hasOther = false;
    for (const range of rule.proto_ranges ?? []) {
        const from = range.from ?? 0;
        const to = range.to ?? 0;
        for (let number = from >>> 8; number <= Math.min(255, to >>> 8); number++) {
            if (isFrag) {
                hasOther = true;
            } else if (number === 6 || (number === 17 && from <= (17 << 8))) {
                hasPorts = true;
            } else if (number === 1 || number === 58 || from <= (number << 8)) {
                hasOther = true;
            }
            if (hasPorts && hasOther) break;
        }
    }
    const isDeadProto = isL4 && !hasOther && !hasPorts;
    const isDeadPorts = isL4 && !hasOther && hasPorts && missingPorts;
    const isDead = isDeadVlan || isDeadIp || isDeadProto || isDeadPorts || !rule.kind;

    return {
        sourceCidrs,
        isEmptySrc: sourceCidrs.length === 0,
        dstCidrs,
        srcPortRanges,
        isAnySrcPort: coversAllPorts(rule.src_port_ranges ?? []) ||
            ((!hasPorts || !isL4) && (rule.src_port_ranges ?? []).length === 0),
        dstPortRanges,
        isAnyDstPort: coversAllPorts(rule.dst_port_ranges ?? []) ||
            ((!hasPorts || !isL4) && (rule.dst_port_ranges ?? []).length === 0),
        protoRanges,
        isAnyProto: coversAllProtos(rule.proto_ranges ?? []) || !isL4,
        vlanRanges,
        isAnyVlan: coversAllVlans(rule.vlan_ranges ?? []),
        deviceNames,
        isL2,
        isDeadVlan,
        isDeadIp,
        isDeadProto,
        isDeadPorts,
        isDead,
    };
};

/** Explain the first empty condition preventing a match. */
export const deadReasonText = (expanded: ReturnType<typeof expandRule>): string => {
    if (expanded.isDeadVlan) return 'VLAN filter is empty — rule matches no packets';
    const { isDeadIp, isDeadProto } = expanded;
    if (isDeadIp && isDeadProto) {
        return "IP sources/destinations don't match and protocol filter is empty — rule matches no packets";
    }
    if (isDeadIp) {
        return "IP sources/destinations don't match — rule matches no packets";
    }
    if (isDeadProto) {
        return 'No matching protocol — rule matches no packets';
    }
    if (expanded.isDeadPorts) {
        return 'A TCP or UDP port side is empty — rule matches no packets';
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

/** A blank field is valid. Every entry in a nonblank list must be a complete port or range. */
export const validPortInput = (raw: string): boolean =>
    !raw.trim() || raw.split(/[,\n]/).every(part => {
        const match = /^(\d+)(?:\s*-\s*(\d+))?$/.exec(part.trim());
        if (!match) return false;
        const from = Number(match[1]);
        const to = Number(match[2] ?? match[1]);
        return from <= to && to <= 65535;
    });

/** Preserve empty fields within the selected layer. */
export const draftToRule = (draft: RuleDraft): Rule => {
    const actions: Action[] = draft.actions.map(kind => ({ kind }));
    const sources = partitionCidrsToTyped(draft.sourceCidrs);
    const destinations = partitionCidrsToTyped(draft.dstCidrs);
    const ip = draft.kind !== RuleKind.RULE_KIND_L2;
    const transport = draft.kind === RuleKind.RULE_KIND_L4;
    const portRanges = (raw: string): PortRange[] => {
        if (!validPortInput(raw)) throw new Error('Invalid port range');
        return parseRangesRaw(raw);
    };
    return {
        kind: draft.kind,
        fragment: transport ? draft.fragment : undefined,
        actions,
        counter: draft.counter || undefined,
        devices: draft.deviceNames.map(name => ({ name })),
        vlan_ranges: parseRangesRaw(draft.vlanRaw),
        sources4: ip ? sources.v4 : [],
        sources6: ip ? sources.v6 : [],
        destinations4: ip ? destinations.v4 : [],
        destinations6: ip ? destinations.v6 : [],
        proto_ranges: transport ? parseProtoRangesRaw(draft.protoRaw) : [],
        src_port_ranges: transport ? portRanges(draft.srcPortRaw) : [],
        dst_port_ranges: transport ? portRanges(draft.dstPortRaw) : [],
    };
};

/** Convert a Rule to a RuleDraft for drawer editing. */
export const ruleToDraft = (rule: Rule): RuleDraft => {
    const expanded = expandRule(rule);
    return {
        kind: rule.kind,
        fragment: rule.fragment,
        sourceCidrs: [...(rule.sources4 ?? []), ...(rule.sources6 ?? [])],
        dstCidrs: [...(rule.destinations4 ?? []), ...(rule.destinations6 ?? [])],
        srcPortRaw: expanded.srcPortRanges.join(', '),
        dstPortRaw: expanded.dstPortRanges.join(', '),
        protoRaw: (rule.proto_ranges ?? []).map(protoRangeToStr).join(', '),
        vlanRaw: expanded.vlanRanges.join(', '),
        deviceNames: [...expanded.deviceNames],
        counter: rule.counter ?? '',
        actions: (rule.actions ?? []).map(a => normalizeActionKind(a.kind)),
    };
};
