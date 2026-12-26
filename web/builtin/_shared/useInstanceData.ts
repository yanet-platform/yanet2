import { useMemo } from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';
import { useDeviceCounters } from '@yanet/core/hooks';
import { deviceTypeManifest } from '@yanet/core/registry';
import { computeAgentUsage, computeMemoryTotals } from '../inspect/utils';

/** Shared data preamble for dashboard and inspect InstanceCard components. */
export const useInstanceData = (instance: InstanceInfo) => {
    const { deviceNames, sourceDeviceNames } = useMemo(() => {
        const deviceNames: string[] = [];
        const sourceDeviceNames = new Set<string>();
        for (let idx = 0; idx < instance.devicesLength(); idx++) {
            const device = instance.devices(idx)!;
            const name = device.name() ?? `device-${idx}`;
            deviceNames.push(name);
            // Stacked devices also count on their parents. Count each packet once.
            if (deviceTypeManifest(device.type() ?? '')?.trafficSource) sourceDeviceNames.add(name);
        }
        return { deviceNames, sourceDeviceNames };
    }, [instance]);

    const { counters: rateCounters, absoluteCounters } = useDeviceCounters(
        deviceNames,
        deviceNames.length > 0,
    );

    const usage = useMemo(() => computeAgentUsage(instance), [instance]);
    const memTotals = useMemo(() => computeMemoryTotals(usage), [usage]);

    return { deviceNames, rateCounters, absoluteCounters, sourceDeviceNames, usage, memTotals };
};
