/**
 * Pure parse helpers shared between the main thread and the YAML import worker.
 *
 * No DOM, no React, no module side-effects beyond js-yaml.
 * Both hooks.ts and yamlImport.worker.ts import from here.
 */

import { TCP_FLAGS, type Transport, type ProtoRange } from '@yanet/core/api/acl';
import { parseRangesRaw } from '@yanet/core/utils';

export { parseRangesRaw, partitionCidrsToTyped } from '@yanet/core/utils';

/** Parse IP protocol numbers (e.g. "6, 17, 47-50") to ProtoRange wire objects. */
export const parseProtoRangesRaw = (raw: string): ProtoRange[] => parseRangesRaw(raw) as ProtoRange[];

const object = (value: unknown): value is Record<string, unknown> =>
    !!value && typeof value === 'object' && !Array.isArray(value);

const validTransport = (value: unknown): value is Transport => {
    if (!object(value) || Object.keys(value).length !== 1) return false;
    const [[name, condition]] = Object.entries(value);
    if (!object(condition)) return false;
    if (name === 'udp') return !Object.keys(condition).length;
    if (name === 'tcp') return Object.entries(condition).every(([key, flag]) =>
        TCP_FLAGS.some(f => f === key) && typeof flag === 'boolean');
    if (name !== 'icmp' && name !== 'icmpv6') return false;
    if (!Object.keys(condition).length) return true;
    const types = condition.types;
    if (Object.keys(condition).length !== 1 || !object(types)) return false;
    return Object.entries(types).every(([key, values]) => key === 'values' && Array.isArray(values) &&
        values.every(v => Number.isInteger(v) && v >= 0 && v <= 255));
};

export const parseTransports = (value: unknown): Transport[] => {
    if (!Array.isArray(value) || !value.every(validTransport)) {
        throw new Error('Expected a list of tcp, udp, icmp or icmpv6 conditions');
    }
    return value;
};

export const transportLabel = (t: Transport): string => {
    if ('udp' in t) return 'UDP';
    if ('tcp' in t) return ['TCP', ...Object.entries(t.tcp).map(([k, v]) => v ? k : '!' + k)].join(' ');
    const [name, icmp] = 'icmp' in t ? ['ICMP', t.icmp] : ['ICMPv6', t.icmpv6];
    return icmp.types ? name + ' ' + (icmp.types.values?.join(',') || 'none') : name;
};
