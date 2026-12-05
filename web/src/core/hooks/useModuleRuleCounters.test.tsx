import { renderHook } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { API } from '../api';
import { useInterpolatedCounters } from './useInterpolatedCounters';
import { useModuleRuleCounters } from './useModuleRuleCounters';

vi.mock('../api', () => ({ API: { counters: { byTags: vi.fn() } } }));
vi.mock('./useInterpolatedCounters', () => ({
    useInterpolatedCounters: vi.fn(() => ({ counters: new Map() })),
}));
vi.mock('./useRollingWindow', () => ({ useRollingWindow: () => new Map() }));

describe('module rule counters', () => {
    it('escapes literal rule names in glob requests and keeps literal result keys', async () => {
        const name = 'rule*[a-z]?{rx,tx}\\.終';
        vi.mocked(API.counters.byTags).mockResolvedValue({
            groups: [{
                tags: [],
                counters: [{ name, instances: [{ values: ['17'] }] }],
            }],
        });
        renderHook(() => useModuleRuleCounters({
            configName: 'acl0',
            rules: [{ id: 'one' }],
            moduleType: 'acl',
            enabled: true,
            counterNames: [name, 'plain.rx'],
            getCounterName: () => name,
        }));
        const calls = vi.mocked(useInterpolatedCounters).mock.calls;
        const options = calls[calls.length - 1][0];
        const counters = await options.fetchCounters();
        expect(API.counters.byTags).toHaveBeenCalledWith({
            tags: [
                { key: 'module_type', value: 'acl' },
                { key: 'module_name', value: 'acl0' },
                { key: 'kind', value: 'module' },
            ],
            query: ['rule\\*\\[a-z\\]\\?{rx,tx}\\\\.終', 'plain.rx'],
        });
        expect(counters.get(name)?.packets).toBe(17n);
        expect(counters.get('plain.rx')?.packets).toBe(0n);
    });
});
