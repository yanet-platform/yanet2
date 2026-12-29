import type { CounterHistoryEntry } from '@yanet/core/hooks/useCounterHistory';
import type { DeviceCounterData } from '@yanet/core/hooks/useDeviceCounters';

export interface DisplayRates {
    rxPps: number;
    txPps: number;
    rxHistory: number[];
    txHistory: number[];
}

export const displayRates = (
    counterData: DeviceCounterData | undefined,
    history: CounterHistoryEntry | undefined
): DisplayRates => {
    return {
        rxPps: counterData?.inputRx.pps ?? 0,
        txPps: counterData?.outputTx.pps ?? 0,
        rxHistory: history?.inputRx ?? [],
        txHistory: history?.outputTx ?? [],
    };
};
