import type { Rule, PortRange, ProtoRange, Transport, Action } from '@yanet/core/api/acl';
import { ActionKind, FragmentKind, RuleKind } from '@yanet/core/api/acl';
import { formatRange } from '@yanet/core/utils';
import type { RuleDraft, RuleItem, TransportDraft } from './types';
import { transportLabel, parseRangesRaw, parseProtoRangesRaw, partitionCidrsToTyped } from './parseHelpers';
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
    const transports = rule.transports ?? [];
    const protoRanges = rule.kind === RuleKind.RULE_KIND_L4
        ? transports.map(transportLabel) : (rule.proto_ranges ?? []).map(formatRange);
    const anyProto = rule.proto_ranges?.some(r => (r.from ?? 0) === 0 && r.to === 255) ?? false;
    const fragment = rule.fragment?.kind;
    if (fragment) protoRanges.push(fragment === FragmentKind.FRAGMENT_KIND_FRAG ? 'non-initial' : 'offset zero');
    const deviceNames = (rule.devices ?? []).map(d => d.name ?? '');

    const isL2 = rule.kind === RuleKind.RULE_KIND_L2;
    const isL4 = rule.kind === RuleKind.RULE_KIND_L4;
    const isDeadIp = !isL2 && !(sources4.length && destinations4.length) &&
        !(sources6.length && destinations6.length);
    const missingPorts = !srcPortRanges.length || !dstPortRanges.length;
    const hasPorts = transports.some(t => 'tcp' in t || 'udp' in t);
    const hasOther = transports.some(t => {
        const icmp = 'icmp' in t ? t.icmp : 'icmpv6' in t ? t.icmpv6 : undefined;
        return icmp && (!icmp.types || !!icmp.types.values?.length);
    });
    const isDeadProto = isL4 ? !hasOther && !hasPorts : !isL2 && !rule.proto_ranges?.length;
    const isDeadPorts = isL4 && !hasOther && hasPorts && missingPorts;
    const isDead = !deviceNames.length || isDeadIp || isDeadProto || isDeadPorts || !rule.kind;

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
        isAnyProto: isL2 || (anyProto && !fragment),
        deviceNames,
        isL2,
        isDeadIp,
        isDeadProto,
        isDeadPorts,
        isDead,
    };
};

/** Explain the first empty condition preventing a match. */
export const deadReasonText = (expanded: ReturnType<typeof expandRule>): string => {
    if (!expanded.deviceNames.length) {
        return 'No devices selected — use * to match all devices';
    }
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

/** Convert a ProtoRange wire object to the range string "A-B". */
export const protoRangeToStr = (r: ProtoRange): string => formatRange(r);

/** A blank field is valid. Every entry in a nonblank list must be a complete port or range. */
export const validRangeInput = (raw: string, max = 65535): boolean =>
    !raw.trim() || raw.split(/[,\n]/).every(part => {
        const match = /^(\d+)(?:\s*-\s*(\d+))?$/.exec(part.trim());
        if (!match) return false;
        const from = Number(match[1]);
        const to = Number(match[2] ?? match[1]);
        return from <= to && to <= max;
    });

export const validTypes = (raw: string): boolean =>
    raw.trim() === '*' || !raw.trim() || raw.split(',').every(t => /^\d+$/.test(t.trim()) && Number(t) <= 255);

const toTransport = (draft: TransportDraft): Transport => {
    if (!('protocol' in draft)) return draft;
    const raw = draft.types.trim();
    if (!validTypes(raw)) throw new Error('Invalid ICMP types');
    const condition = raw === '*' ? {} : { types: { values: raw ? raw.split(',').map(Number) : [] } };
    return draft.protocol === 'icmp' ? { icmp: condition } : { icmpv6: condition };
};

const toTransportDraft = (t: Transport): TransportDraft => {
    if ('tcp' in t || 'udp' in t) return t;
    const icmp = 'icmp' in t ? t.icmp : t.icmpv6;
    return {
        protocol: 'icmp' in t ? 'icmp' : 'icmpv6',
        types: icmp.types ? (icmp.types.values ?? []).join(', ') : '*',
    };
};

/** Preserve empty fields within the selected layer. */
export const draftToRule = (draft: RuleDraft): Rule => {
    const actions: Action[] = draft.actions.map(kind => ({ kind }));
    const sources = partitionCidrsToTyped(draft.sourceCidrs);
    const destinations = partitionCidrsToTyped(draft.dstCidrs);
    const ip = draft.kind !== RuleKind.RULE_KIND_L2;
    const transport = draft.kind === RuleKind.RULE_KIND_L4;
    const l3 = draft.kind === RuleKind.RULE_KIND_L3;
    if (l3 && !validRangeInput(draft.protoRaw, 255)) throw new Error('Invalid IP protocol range');
    const portRanges = (raw: string): PortRange[] => {
        if (!validRangeInput(raw)) throw new Error('Invalid port range');
        return parseRangesRaw(raw);
    };
    return {
        kind: draft.kind,
        fragment: l3 ? draft.fragment : undefined,
        actions,
        counter: draft.counter || undefined,
        devices: draft.deviceNames.map(name => ({ name })),
        sources4: ip ? sources.v4 : [],
        sources6: ip ? sources.v6 : [],
        destinations4: ip ? destinations.v4 : [],
        destinations6: ip ? destinations.v6 : [],
        transports: transport ? draft.transports.map(toTransport) : [],
        proto_ranges: l3 ? parseProtoRangesRaw(draft.protoRaw) : [],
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
        transports: (rule.transports ?? []).map(toTransportDraft),
        protoRaw: (rule.proto_ranges ?? []).map(protoRangeToStr).join(', '),
        deviceNames: [...expanded.deviceNames],
        counter: rule.counter ?? '',
        actions: (rule.actions ?? []).map(a => normalizeActionKind(a.kind)),
    };
};
