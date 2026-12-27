import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest';
import { renderHook, waitFor, act } from '@testing-library/react';

const { createRing, deleteRing, listRings } = vi.hoisted(() => ({
    createRing: vi.fn(),
    deleteRing: vi.fn(),
    listRings: vi.fn(),
}));

vi.mock('@yanet/core/api/ring', () => ({
    ring: { createRing, deleteRing, listRings },
}));

import { encodeBatch } from '@yanet/core/api/ringFixture';
import { decodeRecordBatch } from '@yanet/flatbuffers/ring';
import { pdumpApi } from '@yanet/core/api/pdump';
import { useCaptureFollowsConfig, usePdumpCapture, useRings } from './hooks';
import type { PdumpConfigInfo } from './types';

describe('useRings', () => {
    beforeEach(() => {
        createRing.mockReset();
        deleteRing.mockReset();
        listRings.mockReset();
        listRings.mockResolvedValue([{ name: 'ring0', capacity: 1048576n, publish_batch: 8 }]);
    });

    it('lists the rings the service returns', async () => {
        const { result } = renderHook(() => useRings());
        await waitFor(() => expect(result.current.loading).toBe(false));

        expect(result.current.rings).toEqual([{ name: 'ring0', capacity: 1048576n, publish_batch: 8 }]);
    });

    it('creates a ring and refetches the list on success', async () => {
        createRing.mockResolvedValue({});
        listRings
            .mockResolvedValueOnce([])
            .mockResolvedValueOnce([{ name: 'ring1', capacity: 8n, publish_batch: 8 }]);

        const { result } = renderHook(() => useRings());
        await waitFor(() => expect(result.current.loading).toBe(false));
        expect(result.current.rings).toEqual([]);

        let created: boolean | undefined;
        await act(async () => {
            created = await result.current.createRing('ring1', 8n, undefined);
        });

        expect(created).toBe(true);
        expect(createRing).toHaveBeenCalledWith({ name: 'ring1', capacity: 8n, publish_batch: undefined });
        expect(listRings).toHaveBeenCalledTimes(2);
        await waitFor(() => expect(result.current.rings).toEqual([{ name: 'ring1', capacity: 8n, publish_batch: 8 }]));
    });

    it('reports a failed create and does not refetch past the initial load', async () => {
        createRing.mockRejectedValue(new Error('name already exists'));

        const { result } = renderHook(() => useRings());
        await waitFor(() => expect(result.current.loading).toBe(false));

        let created: boolean | undefined;
        await act(async () => {
            created = await result.current.createRing('ring0', 8n, undefined);
        });

        expect(created).toBe(false);
        expect(listRings).toHaveBeenCalledTimes(1);
    });

    it('deletes a ring and refetches the list on success', async () => {
        deleteRing.mockResolvedValue({});
        listRings
            .mockResolvedValueOnce([{ name: 'ring0', capacity: 8n, publish_batch: 8 }])
            .mockResolvedValueOnce([]);

        const { result } = renderHook(() => useRings());
        await waitFor(() => expect(result.current.loading).toBe(false));

        let deleted: boolean | undefined;
        await act(async () => {
            deleted = await result.current.deleteRing('ring0');
        });

        expect(deleted).toBe(true);
        expect(deleteRing).toHaveBeenCalledWith({ name: 'ring0' });
        expect(listRings).toHaveBeenCalledTimes(2);
        await waitFor(() => expect(result.current.rings).toEqual([]));
    });

    it('reports a failed delete (e.g. a ring still bound by a config) and does not refetch', async () => {
        deleteRing.mockRejectedValue(new Error('FailedPrecondition: ring is linked by config pdump:main'));

        const { result } = renderHook(() => useRings());
        await waitFor(() => expect(result.current.loading).toBe(false));

        let deleted: boolean | undefined;
        await act(async () => {
            deleted = await result.current.deleteRing('ring0');
        });

        expect(deleted).toBe(false);
        expect(listRings).toHaveBeenCalledTimes(1);
    });
});

describe('capture ring loss', () => {
    afterEach(() => vi.restoreAllMocks());

    const capture = (lostBefore: bigint, ...bytes: number[]) =>
        decodeRecordBatch(encodeBatch({ lostBefore, data: Uint8Array.of(...bytes) })).records(0)!;

    it('keeps raw bytes and adds loss counts beyond the safe integer range', async () => {
        const stream = vi.spyOn(pdumpApi, 'readCapture').mockImplementation(() => {});
        const { result, unmount } = renderHook(() => usePdumpCapture(false));
        act(() => result.current.startCapture('demo'));
        const { onMessage } = stream.mock.calls[0]![1];
        act(() => {
            onMessage(capture(0n, 1, 2));
            onMessage(capture(2n ** 53n + 1n, 3, 4));
            onMessage(capture(4n, 5, 6));
        });
        await waitFor(() => expect(result.current.lossByConfig.demo).toBe(2n ** 53n + 5n));
        expect(result.current.packetsByConfig.demo?.map(p => Array.from(p.parsed.raw))).toEqual([[1, 2], [3, 4], [5, 6]]);
        unmount();
    });

    it('keeps a small packet without retaining the entire batch', async () => {
        const stream = vi.spyOn(pdumpApi, 'readCapture').mockImplementation(() => {});
        const { result, unmount } = renderHook(() => usePdumpCapture(false));
        act(() => result.current.startCapture('demo'));
        const batch = decodeRecordBatch(encodeBatch(
            { data: Uint8Array.of(1, 2), timestamp: 1754049600123456789n, packetLen: 64 },
            { data: new Uint8Array(16384) },
        ));
        act(() => stream.mock.calls[0]![1].onMessage(batch.records(0)!));
        await waitFor(() => expect(result.current.packetsByConfig.demo).toHaveLength(1));
        const packet = result.current.packetsByConfig.demo![0]!;
        expect(packet.parsed.raw.buffer.byteLength).toBe(2);
        expect(packet).toMatchObject({
            timestampNs: 1754049600123456789n, packetLen: 64, workerIdx: 1, pipelineIdx: 2, queue: 4, deviceId: 5,
        });
        unmount();
    });

    it('counts losses while paused, isolates streams and keeps the final count until restart', () => {
        const stream = vi.spyOn(pdumpApi, 'readCapture').mockImplementation(() => {});
        const { result, unmount } = renderHook(() => usePdumpCapture(true));
        act(() => result.current.startCapture('a'));
        const first = stream.mock.calls[0]![1];
        act(() => {
            first.onMessage(capture(7n));
            result.current.startCapture('b');
        });
        const second = stream.mock.calls[1]![1];
        act(() => {
            first.onMessage(capture(20n));
            first.onEnd?.();
            second.onMessage(capture(2n));
            result.current.clearPackets('a');
            second.onMessage(capture(3n));
        });
        expect(result.current.liveConfig).toBe('b');
        act(() => result.current.stopCapture());
        expect(result.current.lossByConfig).toEqual({ a: 7n, b: 5n });
        act(() => result.current.startCapture('a'));
        expect(result.current.lossByConfig).toEqual({ a: 0n, b: 5n });
        unmount();
    });

    it('restarts packet numbering after clearing a stopped capture', async () => {
        const stream = vi.spyOn(pdumpApi, 'readCapture').mockImplementation(() => {});
        const { result, unmount } = renderHook(() => usePdumpCapture(false));
        act(() => result.current.startCapture('demo'));
        act(() => stream.mock.calls[0]![1].onMessage(capture(0n, 1, 2)));
        await waitFor(() => expect(result.current.packetsByConfig.demo).toHaveLength(1));
        act(() => {
            result.current.stopCapture();
            result.current.clearPackets('demo');
            result.current.startCapture('demo');
        });
        act(() => stream.mock.calls[1]![1].onMessage(capture(0n, 3, 4)));
        await waitFor(() => expect(result.current.packetsByConfig.demo).toHaveLength(1));
        expect(result.current.packetsByConfig.demo?.[0]?.id).toBe(0);
        unmount();
    });
});

describe('capture following its config', () => {
    afterEach(() => vi.restoreAllMocks());

    const config = (name: string, ring: string): PdumpConfigInfo => ({ name, config: { ring_name: ring } });

    // A capture of "demo" started over the given list.
    //
    // Its read function names the ring the capture started last reads, in a
    // render of its own: on the page the ring arrives from a request made
    // after the capture started. Until it is called the capture names no
    // ring.
    const renderFollow = (configs: PdumpConfigInfo[] | null) => {
        const nameRing: ((ring: string) => void)[] = [];
        vi.spyOn(pdumpApi, 'readCapture').mockImplementation((_name, callbacks) => {
            nameRing.push((ring) => callbacks.onRing?.(ring));
        });
        const rendered = renderHook(
            ({ list }: { list: PdumpConfigInfo[] | null }) => {
                const capture = usePdumpCapture(false);
                useCaptureFollowsConfig(capture, list);
                return capture;
            },
            { initialProps: { list: configs } },
        );
        act(() => rendered.result.current.startCapture('demo'));
        const read = (ring: string) => act(() => nameRing[nameRing.length - 1]!(ring));
        return { result: rendered.result, rerender: rendered.rerender, unmount: rendered.unmount, read };
    };

    it('keeps reading when a list loaded since keeps the ring it reads', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r0');
        rerender({ list: [config('demo', 'r0'), config('other', 'r1')] });

        expect(result.current.liveConfig).toBe('demo');
        unmount();
    });

    it('stops when a list loaded since shows the config with another ring', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r0');
        rerender({ list: [config('demo', 'r1')] });

        expect(result.current.liveConfig).toBeNull();
        unmount();
    });

    it('stops when a list loaded since no longer holds the config', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r0');
        rerender({ list: [config('other', 'r1')] });

        expect(result.current.liveConfig).toBeNull();
        unmount();
    });

    it('keeps reading when a list could not load the details of the config', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r0');
        rerender({ list: [{ name: 'demo' }, config('other', 'r1')] });

        expect(result.current.liveConfig).toBe('demo');
        unmount();
    });

    it('ends nothing until the capture names its ring', () => {
        const { result, rerender, unmount } = renderFollow([config('demo', 'r0')]);

        rerender({ list: [config('demo', 'r1')] });

        expect(result.current.liveConfig).toBe('demo');
        unmount();
    });

    it('stops once the capture names a ring a list loaded before disagrees with', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        rerender({ list: [config('demo', 'r1')] });
        read('r0');

        expect(result.current.liveConfig).toBeNull();
        unmount();
    });

    it('keeps reading when the list it was started on is older than the config', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r1');
        expect(result.current.liveConfig).toBe('demo');
        rerender({ list: [config('demo', 'r1')] });

        expect(result.current.liveConfig).toBe('demo');
        unmount();
    });

    it('stops when the config is saved with another ring after the capture started', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r1');
        rerender({ list: [config('demo', 'r2')] });

        expect(result.current.liveConfig).toBeNull();
        unmount();
    });

    it('keeps reading while the list is loading or failed to load', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r0');
        rerender({ list: null });

        expect(result.current.liveConfig).toBe('demo');
        unmount();
    });

    it('takes the list it is restarted on as its own, older than the config or not', () => {
        const { result, rerender, read, unmount } = renderFollow([config('demo', 'r0')]);

        read('r0');
        rerender({ list: [config('demo', 'r0'), config('other', 'r1')] });
        // The config was saved with another ring before the restart, which
        // the list shown has not caught up with.
        act(() => result.current.startCapture('demo'));
        read('r2');

        expect(result.current.liveConfig).toBe('demo');
        rerender({ list: [config('demo', 'r2')] });
        expect(result.current.liveConfig).toBe('demo');
        rerender({ list: [config('demo', 'r3')] });

        expect(result.current.liveConfig).toBeNull();
        unmount();
    });
});
