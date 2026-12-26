import { renderHook } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { Builder } from 'flatbuffers';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { API } from '../api';
import { useInterpolatedCounters } from './useInterpolatedCounters';
import { useModuleRuleCounters } from './useModuleRuleCounters';

vi.mock('../api', () => ({ API: { counters: { byTags: vi.fn() } } }));
vi.mock('./useInterpolatedCounters', () => ({
    useInterpolatedCounters: vi.fn(() => ({ counters: new Map() })),
}));
vi.mock('./useRollingWindow', () => ({ useRollingWindow: () => new Map() }));

/** Return one packet count for a named rule. */
const ruleCounter = (name: string, packets: bigint) => {
    const builder = new Builder();
    const values = fb.CounterInstanceInfo.createValuesVector(builder, [packets]);
    const instance = fb.CounterInstanceInfo.createCounterInstanceInfo(builder, values);
    const instances = fb.CounterInfo.createInstancesVector(builder, [instance]);
    const counter = fb.CounterInfo.createCounterInfo(builder, builder.createString(name), instances);
    const counters = fb.CounterGroup.createCountersVector(builder, [counter]);
    const group = fb.CounterGroup.createCounterGroup(builder, 0, counters);
    const groups = fb.CountersByTagsResponse.createGroupsVector(builder, [group]);
    builder.finish(fb.CountersByTagsResponse.createCountersByTagsResponse(builder, groups));
    return fb.CountersByTagsResponse.deserialize(builder.asUint8Array());
};

describe('module rule counters', () => {
    it.each([
        { moduleType: 'acl', counterKind: 'runtime' },
        { moduleType: 'forward', counterKind: 'module' },
    ] as const)('queries $moduleType $counterKind counters by literal name', async ({ moduleType, counterKind }) => {
        const name = 'rule*[a-z]?{rx,tx}\\.終';
        vi.mocked(API.counters.byTags).mockResolvedValue(ruleCounter(name, 17n));
        renderHook(() => useModuleRuleCounters({
            configName: 'edge',
            rules: [{ id: 'one' }],
            moduleType,
            counterKind,
            enabled: true,
            counterNames: [name, 'plain.rx'],
            getCounterName: () => name,
        }));
        const calls = vi.mocked(useInterpolatedCounters).mock.calls;
        const options = calls[calls.length - 1][0];
        const counters = await options.fetchCounters();
        expect(API.counters.byTags).toHaveBeenCalledWith({
            tags: [
                { key: 'module_type', value: moduleType },
                { key: 'module_name', value: 'edge' },
                { key: 'kind', value: counterKind },
            ],
            query: ['rule\\*\\[a-z\\]\\?{rx,tx}\\\\.終', 'plain.rx'],
        });
        expect(counters.get(name)?.packets).toBe(17n);
        expect(counters.get('plain.rx')?.packets).toBe(0n);
    });
});
