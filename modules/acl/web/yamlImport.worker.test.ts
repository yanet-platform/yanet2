import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import type { Rule } from '@yanet/core/api/acl';

const worker = {
    postMessage: vi.fn(),
    onmessage: undefined as undefined | ((event: MessageEvent) => Promise<void>),
};

beforeAll(async () => {
    vi.stubGlobal('self', worker);
    await import('./yamlImport.worker');
});

afterAll(() => vi.unstubAllGlobals());

/** Runs a file through the worker and returns its final response after any progress events. */
const parse = async (text: string): Promise<{ type: string; message?: string; rules?: Rule[] }> => {
    worker.postMessage.mockClear();
    await worker.onmessage!(new MessageEvent('message', { data: { type: 'parse', text } }));
    return worker.postMessage.mock.lastCall![0];
};

describe('ACL file import', () => {
    it('distinguishes an empty selector list from the wildcard', async () => {
        const result = await parse(`rules:
  - kind: RULE_KIND_L2
    devices: []
  - kind: RULE_KIND_L2
    devices: [{name: "*"}]`);
        expect(result.rules?.map(rule => rule.devices)).toEqual([[], [{ name: '*' }]]);
    });

    it.each(['{name: ""}', '{}', 'null'])('rejects invalid device selectors such as %s', async entry => {
        const result = await parse(`rules: [{kind: RULE_KIND_L2, devices: [{name: "*"}, ${entry}]}]`);
        expect(result.type).toBe('error');
        expect(result.message).toContain('devices[1]');
    });

    it.each(['{}', 'kind: RULE_KIND_UNSPECIFIED', 'kind: RULE_KIND_L5', 'kind: 99', 'kind: constructor', 'fragment: {kind: FRAGMENT_KIND_FRGA}',
        'fragment: {kind: 3}', 'fragment: Frag'])('rejects the entire file for %s', async field => {
        const row = field.startsWith('fragment') ? `kind: RULE_KIND_L3\n    ${field}` : field;
        const result = await parse(`rules:\n  - kind: RULE_KIND_L2\n  - ${row}`);
        expect(result.type).toBe('error');
        expect(result.message).toContain('rules[1]');
    });

    it.each(['kind: RULE_KIND_L2\n    sources4: [10.0.0.0/8]', 'kind: RULE_KIND_L3\n    proto_ranges: [{from: 0, to: 65535}]'])(
        'rejects fields outside the declared layer for %s', async row => {
            const result = await parse(`rules:\n  - ${row}`);
            expect(result.type).toBe('error');
        },
    );

    it('keeps typed transport alternatives', async () => {
        const result = await parse('rules:\n  - kind: RULE_KIND_L4\n    transports: [{tcp: {ack: false}}, {icmp: {types: {values: []}}}]');
        expect(result.rules?.[0].transports).toEqual([{ tcp: { ack: false } }, { icmp: { types: { values: [] } } }]);
    });

    it.each(['fragment: {kind: 0}', 'proto_ranges: [{from: 6, to: 6}]', 'transports: [{any: {}}]',
        'transports: [{tcp: {}, udp: {}}]', 'transports: [{icmp: {types: {values: [256]}}}]'])(
        'rejects invalid L4 conditions %s', async field => {
            const result = await parse(`rules:\n  - kind: RULE_KIND_L4\n    ${field}`);
            expect(result.type).toBe('error');
        },
    );

    it('rejects invalid kinds after the first conversion chunk', async () => {
        const result = await parse('rules:\n' + '  - kind: RULE_KIND_L2\n'.repeat(2000) + '  - kind: UNKNOWN');
        expect(result.type).toBe('error');
        expect(result.message).toContain('rules[2000]');
    });

    it('preserves numeric and named kinds, including fragment zero', async () => {
        const result = await parse(`rules:
  - kind: RULE_KIND_L3
    fragment: {kind: 2}
  - kind: 2
    fragment: {kind: FRAGMENT_KIND_NONE}
  - kind: RULE_KIND_L3
    fragment: {kind: 0}
  - kind: RULE_KIND_L2`);
        expect(result.type).toBe('done');
        expect(result.rules?.map(rule => [rule.kind, rule.fragment?.kind]))
            .toEqual([[2, 2], [2, 1], [2, 0], [1, undefined]]);
    });
});
