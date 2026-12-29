import { describe, expect, it } from 'vitest';
import { displayRates } from './displayRates';
import type { DeviceCounterData } from '@yanet/core/hooks/useDeviceCounters';
import type { CounterHistoryEntry } from '@yanet/core/hooks/useCounterHistory';

const makeCounterData = (overrides: Partial<Record<keyof DeviceCounterData, number>>): DeviceCounterData => {
    const zero = { pps: 0, bps: 0 };
    return {
        inputRx: { ...zero, pps: overrides.inputRx ?? 0 },
        inputTx: { ...zero, pps: overrides.inputTx ?? 0 },
        inputEntry: { ...zero, pps: overrides.inputEntry ?? 0 },
        inputDrop: { ...zero, pps: overrides.inputDrop ?? 0 },
        outputRx: { ...zero, pps: overrides.outputRx ?? 0 },
        outputTx: { ...zero, pps: overrides.outputTx ?? 0 },
        outputDrop: { ...zero, pps: overrides.outputDrop ?? 0 },
    } as DeviceCounterData;
};

const makeHistory = (overrides: Partial<CounterHistoryEntry>): CounterHistoryEntry => ({
    inputRx: [],
    inputTx: [],
    inputEntry: [],
    inputDrop: [],
    outputRx: [],
    outputTx: [],
    outputDrop: [],
    ...overrides,
});

describe('displayRates', () => {
    it('shows outputTx for a plain device', () => {
        const counterData = makeCounterData({ inputTx: 99, outputTx: 11 });
        const history = makeHistory({ inputTx: [9, 9, 9], outputTx: [1, 1] });

        const result = displayRates(counterData, history);

        expect(result.txPps).toBe(11);
        expect(result.txHistory).toEqual([1, 1]);
    });

    it('returns zeros when counter data and history are missing', () => {
        const result = displayRates(undefined, undefined);

        expect(result).toEqual({ rxPps: 0, txPps: 0, rxHistory: [], txHistory: [] });
    });
});
