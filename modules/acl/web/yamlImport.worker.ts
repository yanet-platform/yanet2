/**
 * Web Worker for off-main-thread YAML/JSON import.
 *
 * Message protocol:
 *   In  (main → worker): { type: 'parse', text: string, format?: 'yaml' | 'json' }
 *   Out (worker → main): { type: 'progress', stage: 'yaml' | 'rules', done: number, total: number }
 *                      | { type: 'done', rules: Rule[] }
 *                      | { type: 'error', message: string }
 */

import yaml from 'js-yaml';
import { ActionKind, RuleKind, RULE_KIND_FROM_NAME, FRAGMENT_KIND_FROM_NAME } from '@yanet/core/api/acl';
import type { Rule } from '@yanet/core/api/acl';
import { parseTransports, partitionCidrsToTyped } from './parseHelpers';

/** Raw shape of an action entry in the YAML schema. */
interface YamlAction {
    kind?: string;
}

/** Raw shape of a rule entry in the YAML schema. */
interface YamlRule {
    kind?: unknown;
    fragment?: unknown;
    srcs?: unknown;
    dsts?: unknown;
    sources4?: unknown;
    sources6?: unknown;
    destinations4?: unknown;
    destinations6?: unknown;
    src_port_ranges?: unknown;
    dst_port_ranges?: unknown;
    proto_ranges?: unknown;
    transports?: unknown;
    devices?: unknown;
    counter?: unknown;
    actions?: unknown;
}

const ACTION_KIND_FROM_STRING: Record<string, ActionKind> = {
    ACTION_KIND_PASS: ActionKind.ACTION_KIND_PASS,
    ACTION_KIND_DENY: ActionKind.ACTION_KIND_DENY,
    ACTION_KIND_COUNT: ActionKind.ACTION_KIND_COUNT,
    ACTION_KIND_CHECK_STATE: ActionKind.ACTION_KIND_CHECK_STATE,
    ACTION_KIND_CREATE_STATE: ActionKind.ACTION_KIND_CREATE_STATE,
    ACTION_KIND_LOG: ActionKind.ACTION_KIND_LOG,
};

const parseStringArray = (val: unknown): string[] => {
    if (!Array.isArray(val)) return [];
    return (val as unknown[]).filter((s): s is string => typeof s === 'string');
};

/** Convert an array of {from, to} YAML objects to wire range objects. */
const rangesFromObjects = (val: unknown): Array<{ from: number; to: number }> => {
    if (val === undefined) return [];
    if (!Array.isArray(val)) throw new Error('Expected a range list');
    const results: Array<{ from: number; to: number }> = [];
    for (const item of val as unknown[]) {
        if (!item || typeof item !== 'object' || Array.isArray(item)) throw new Error('Expected a range');
        const obj = item as Record<string, unknown>;
        const from = obj.from ?? 0;
        const to = obj.to ?? 0;
        if (typeof from !== 'number' || typeof to !== 'number' || !Number.isInteger(from) ||
            !Number.isInteger(to) || from < 0 || from > to || to > 65535) throw new Error('Invalid range');
        results.push({ from, to });
    }
    return results;
};

/** Only omitted kinds may fall back to the protobuf default. */
const readKind = <T extends number>(raw: unknown, names: Readonly<Record<string, T>>, field: string): T | undefined => {
    if (raw === undefined) return undefined;
    if (typeof raw === 'string' && Object.prototype.hasOwnProperty.call(names, raw)) return names[raw];
    if (typeof raw === 'number') {
        const value = Object.values(names).find(n => n === raw);
        if (value !== undefined) return value;
    }
    throw new Error(`Unknown ${field} value`);
};

const convertRow = (r: unknown): Rule => {
    if (!r || typeof r !== 'object') return {};
    const row = r as YamlRule;

    const sources = partitionCidrsToTyped([
        ...parseStringArray(row.srcs),
        ...parseStringArray(row.sources4),
        ...parseStringArray(row.sources6),
    ]);
    const destinations = partitionCidrsToTyped([
        ...parseStringArray(row.dsts),
        ...parseStringArray(row.destinations4),
        ...parseStringArray(row.destinations6),
    ]);

    const src_port_ranges = rangesFromObjects(row.src_port_ranges);
    const dst_port_ranges = rangesFromObjects(row.dst_port_ranges);
    const proto_ranges = rangesFromObjects(row.proto_ranges);

    const devicesRaw = Array.isArray(row.devices) ? row.devices as unknown[] : [];
    const devices = devicesRaw
        .map((d, idx) => {
            if (!d || typeof d !== 'object' || !('name' in d) || typeof d.name !== 'string' || !d.name) {
                throw new Error(`devices[${idx}] requires a nonempty name, use * for all devices`);
            }
            return { name: d.name };
        });
    const counter = typeof row.counter === 'string' ? row.counter : undefined;

    const actionsRaw = Array.isArray(row.actions) ? row.actions as unknown[] : [];
    const actions = actionsRaw
        .filter((a): a is YamlAction => !!a && typeof a === 'object')
        .map((a): { kind: ActionKind } | null => {
            if (typeof a.kind !== 'string') return null;
            const kind = ACTION_KIND_FROM_STRING[a.kind];
            if (kind === undefined) return null;
            return { kind };
        })
        .filter((a): a is { kind: ActionKind } => a !== null);

    const kind = readKind(row.kind, RULE_KIND_FROM_NAME, 'kind');
    if (!kind) throw new Error('A rule kind is required');
    let fragment: Rule['fragment'];
    if (row.fragment != null) {
        if (typeof row.fragment !== 'object' || Array.isArray(row.fragment)) {
            throw new Error('Expected a fragment object');
        }
        const raw = (row.fragment as { kind?: unknown }).kind;
        fragment = { kind: readKind(raw, FRAGMENT_KIND_FROM_NAME, 'fragment.kind') };
    }

    if (kind === RuleKind.RULE_KIND_L2 && (sources.v4.length || sources.v6.length ||
        destinations.v4.length || destinations.v6.length)) {
        throw new Error('L2 rules cannot contain networks');
    }
    const transports = parseTransports(row.transports === undefined ? [] : row.transports);
    if (kind !== RuleKind.RULE_KIND_L3 && (proto_ranges.length || fragment)) {
        throw new Error('Protocol ranges and fragment conditions require L3');
    }
    if (proto_ranges.some(r => r.to > 255)) throw new Error('Invalid IP protocol range');
    if (kind !== RuleKind.RULE_KIND_L4 && (transports.length || src_port_ranges.length || dst_port_ranges.length)) {
        throw new Error('Transport and port conditions require L4');
    }

    return {
        kind,
        fragment,
        sources4: sources.v4,
        sources6: sources.v6,
        destinations4: destinations.v4,
        destinations6: destinations.v6,
        src_port_ranges,
        dst_port_ranges,
        proto_ranges,
        transports,
        devices,
        counter,
        actions,
    };
};

/** Convert raw rule rows in chunks, posting progress after each chunk. */
const convertRulesChunked = (rawRules: unknown[]): Promise<Rule[]> => {
    const CHUNK_SIZE = 2000;
    const total = rawRules.length;
    const results: Rule[] = new Array(total);

    return new Promise((resolve, reject) => {
        let offset = 0;

        const processChunk = (): void => {
            const end = Math.min(offset + CHUNK_SIZE, total);
            for (let idx = offset; idx < end; idx++) {
                const row = rawRules[idx];
                try {
                    results[idx] = convertRow(row);
                } catch (err) {
                    reject(new Error(`rules[${idx}]: ${(err as Error).message}`));
                    return;
                }
            }
            offset = end;

            self.postMessage({ type: 'progress', stage: 'rules', done: offset, total });

            if (offset < total) {
                setTimeout(processChunk, 0);
            } else {
                resolve(results);
            }
        };

        processChunk();
    });
};

self.onmessage = async (e: MessageEvent<{ type: string; text: string; format?: 'yaml' | 'json' }>): Promise<void> => {
    if (e.data.type !== 'parse') return;

    const { text, format = 'yaml' } = e.data;

    self.postMessage({ type: 'progress', stage: 'yaml', done: 0, total: 1 });

    let parsed: unknown;
    try {
        if (format === 'json') {
            parsed = JSON.parse(text);
        } else {
            parsed = yaml.load(text);
        }
    } catch (err) {
        const label = format === 'json' ? 'JSON parse error' : 'YAML parse error';
        self.postMessage({ type: 'error', message: `${label}: ${(err as Error).message}` });
        return;
    }

    self.postMessage({ type: 'progress', stage: 'yaml', done: 1, total: 1 });

    if (!parsed || typeof parsed !== 'object') {
        self.postMessage({ type: 'error', message: 'Expected an object with a "rules" list.' });
        return;
    }

    const doc = parsed as Record<string, unknown>;
    if (!Array.isArray(doc['rules'])) {
        self.postMessage({ type: 'error', message: 'Expected a top-level "rules" list.' });
        return;
    }

    const rawRules = doc['rules'] as unknown[];

    try {
        const rules = await convertRulesChunked(rawRules);
        self.postMessage({ type: 'done', rules });
    } catch (err) {
        self.postMessage({ type: 'error', message: `Conversion error: ${(err as Error).message}` });
    }
};
