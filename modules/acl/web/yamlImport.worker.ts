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
import { ActionKind, RULE_KIND_FROM_NAME, FRAGMENT_KIND_FROM_NAME } from '@yanet/core/api/acl';
import type { Rule } from '@yanet/core/api/acl';
import { partitionCidrsToTyped } from './parseHelpers';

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
    vlan_ranges?: unknown;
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
    if (!Array.isArray(val)) return [];
    const results: Array<{ from: number; to: number }> = [];
    for (const item of val as unknown[]) {
        if (!item || typeof item !== 'object') continue;
        const obj = item as Record<string, unknown>;
        const from = typeof obj['from'] === 'number' ? obj['from'] : Number(obj['from'] ?? 0);
        const to = typeof obj['to'] === 'number' ? obj['to'] : Number(obj['to'] ?? 0);
        if (isNaN(from) || isNaN(to)) continue;
        results.push({ from, to });
    }
    return results;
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
    const vlan_ranges = rangesFromObjects(row.vlan_ranges);

    const devicesRaw = Array.isArray(row.devices) ? row.devices as unknown[] : [];
    const devices = devicesRaw
        .filter((d): d is Record<string, unknown> => !!d && typeof d === 'object')
        .map(d => ({ name: typeof d['name'] === 'string' ? d['name'] : '' }))
        .filter(d => d.name !== '');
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

    // The declared rule kind travels by its name, the number the wire
    // carries; an unknown or absent one keeps the historical inference.
    const kind = typeof row.kind === 'string' ? RULE_KIND_FROM_NAME[row.kind] : undefined;

    // The fragment condition travels by its kind's declared name.
    const fragmentRaw = (r as YamlRule).fragment;
    const fragmentName = fragmentRaw && typeof fragmentRaw === 'object' &&
        typeof (fragmentRaw as { kind?: unknown }).kind === 'string'
        ? (fragmentRaw as { kind: string }).kind
        : undefined;
    const fragment = fragmentName !== undefined && FRAGMENT_KIND_FROM_NAME[fragmentName] !== undefined
        ? { kind: FRAGMENT_KIND_FROM_NAME[fragmentName] }
        : undefined;

    // A port side the entry leaves out stays empty: an empty range
    // list matches nothing, and the file keeps saying exactly that.
    // The blank-field wildcard is the drawer's authoring default
    // alone - activating a dead rule is an edit, not an import.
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
        vlan_ranges,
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
                if (row && typeof row === 'object' && 'transports' in row) {
                    reject(new Error(`rules[${idx}].transports is unsupported in ACL files. Use proto_ranges instead.`));
                    return;
                }
                results[idx] = convertRow(row);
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
