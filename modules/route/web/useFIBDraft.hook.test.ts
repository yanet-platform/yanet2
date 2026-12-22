import { describe, it, expect, vi, beforeEach } from 'vitest';
import { renderHook, waitFor, act } from '@testing-library/react';

const { showFIB, updateFIB, listConfigs } = vi.hoisted(() => ({
    showFIB: vi.fn(),
    updateFIB: vi.fn(),
    listConfigs: vi.fn(),
}));

vi.mock('@yanet/core/api', async () => {
    const actual = await vi.importActual<typeof import('@yanet/core/api')>('@yanet/core/api');
    return {
        ...actual,
        inventoryConfigNames: vi.fn(async () => []),
        API: {
            ...actual.API,
            route: { listConfigs, showFIB, updateFIB },
        },
    };
});

import { useFIBDraft } from './useFIBDraft';

const fibResp = (device: string) => ({
    entries: [{
        range: { start: '10.0.0.0', end: '10.0.0.255' },
        nexthops: [{ dst_mac: 'aa:bb:cc:dd:ee:ff', src_mac: '11:22:33:44:55:66', device, counter: '' }],
    }],
});

describe('useFIBDraft commitConfig', () => {
    beforeEach(() => {
        showFIB.mockReset();
        updateFIB.mockReset();
        listConfigs.mockReset();
        listConfigs.mockResolvedValue({ configs: ['route0', 'route1'] });
        showFIB.mockImplementation(async ({ name }: { name: string }) => fibResp(name === 'route0' ? 'eth0' : 'eth1'));
        updateFIB.mockResolvedValue({});
    });

    it('leaves other configs\' tabs and dirty state intact after committing one', async () => {
        const { result } = renderHook(() => useFIBDraft());

        await waitFor(() => expect(result.current.loading).toBe(false));
        expect(result.current.draftConfigs).toEqual(['route0', 'route1']);

        act(() => {
            result.current.dispatchDraft({
                type: 'UPDATE_ROW',
                configName: 'route1',
                id: result.current.draftRows('route1')[0].id,
                patch: { device: 'eth9' },
            });
        });
        expect(result.current.isDirty('route1')).toBe(true);

        await act(async () => {
            await result.current.commitConfig('route0');
        });

        expect(result.current.draftConfigs).toEqual(['route0', 'route1']);
        expect(result.current.isDirty('route1')).toBe(true);
        expect(result.current.draftRows('route1')[0].device).toBe('eth9');
    });

    it('keeps the host and both surrounding ranges when saving a draft', async () => {
        const { nexthops } = fibResp('eth0').entries[0];
        const entries = [
            { range: { start: '10.0.0.0', end: '10.0.0.6' }, nexthops },
            { range: { start: '10.0.0.8', end: '10.0.0.255' }, nexthops },
        ];
        const hosts = [{
            address: '10.0.0.7',
            nexthop: { dst_mac: 'aa:bb:cc:dd:ee:01', src_mac: '11:22:33:44:55:66', device: 'eth0' },
        }];
        showFIB.mockResolvedValue({ entries, hosts });
        const { result } = renderHook(() => useFIBDraft());

        await waitFor(() => expect(result.current.loading).toBe(false));
        await act(async () => {
            await result.current.commitConfig('route0');
        });

        expect(updateFIB).toHaveBeenCalledWith({
            module_name: 'route0',
            entries: expect.arrayContaining(entries),
            hosts,
        });
        expect(updateFIB.mock.calls[0][0].entries).toHaveLength(2);
    });

    it('keeps hosts on the next save if refreshing the edited rows failed', async () => {
        const hosts = [{ address: '10.0.1.7' }];
        listConfigs.mockResolvedValue({ configs: ['route0'] });
        showFIB.mockResolvedValueOnce({ ...fibResp('eth0'), hosts });
        const { result } = renderHook(() => useFIBDraft());
        await waitFor(() => expect(result.current.loading).toBe(false));
        act(() => result.current.dispatchDraft({
            type: 'UPDATE_ROW',
            configName: 'route0',
            id: result.current.draftRows('route0')[0].id,
            patch: { device: 'eth9' },
        }));
        showFIB.mockRejectedValueOnce(new Error('refresh failed'));
        await act(async () => {
            await result.current.commitConfig('route0');
        });
        await act(async () => {
            await result.current.commitConfig('route0');
        });

        expect(updateFIB).toHaveBeenNthCalledWith(2, expect.objectContaining({ hosts }));
    });

    it('does not copy hosts to a new config with the same name on another gateway', async () => {
        listConfigs.mockResolvedValue({ configs: ['route0'] });
        showFIB.mockResolvedValue({ ...fibResp('eth0'), hosts: [{ address: '10.0.1.7' }] });
        const first = renderHook(() => useFIBDraft());
        await waitFor(() => expect(first.result.current.loading).toBe(false));
        first.unmount();

        listConfigs.mockResolvedValue({ configs: [] });
        const { result } = renderHook(() => useFIBDraft());
        await waitFor(() => expect(result.current.loading).toBe(false));
        act(() => result.current.dispatchDraft({ type: 'ADD_CONFIG', configName: 'route0' }));
        await act(async () => {
            await result.current.commitConfig('route0');
        });

        expect(updateFIB).toHaveBeenCalledWith({ module_name: 'route0', entries: [], hosts: [] });
    });
});
