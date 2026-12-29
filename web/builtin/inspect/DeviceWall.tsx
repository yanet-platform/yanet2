import React, { useMemo } from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';
import type { DeviceCounterData, DeviceAbsoluteData } from '@yanet/core/hooks';
import { useDeviceTrendSeries } from './hooks';
import { DeviceTile } from './DeviceTile';

export interface DeviceWallProps {
    instance: InstanceInfo;
    rateCounters: Map<string, DeviceCounterData>;
    absoluteCounters: Map<string, DeviceAbsoluteData>;
}

/** Grid of device tiles showing per-device RX traffic sparklines. */
export const DeviceWall: React.FC<DeviceWallProps> = ({
    instance,
    rateCounters,
    absoluteCounters,
}) => {
    const rxTrend = useDeviceTrendSeries(rateCounters, 'inputRx');
    const phyCount = useMemo(() => {
        let count = 0;
        for (let idx = 0; idx < instance.devicesLength(); idx++) {
            if (!instance.devices(idx)!.logical()) count++;
        }
        return count;
    }, [instance]);
    const logicalCount = instance.devicesLength() - phyCount;

    return (
        <div id="iv-section-devices" className="iv-device-wall">
            <div className="iv-device-wall__header">
                <span className="iv-label">
                    DEVICES{' '}
                    <span className="iv-label__count">{instance.devicesLength()}</span>
                    <span className="iv-label__plain"> ◼ physical ·</span>
                    <span className="iv-label__logical"> ◆ logical</span>
                </span>
                <span className="iv-device-wall__legend">
                    {phyCount} phy · {logicalCount} logical
                </span>
            </div>
            <div className="iv-device-wall__grid iv-scroll">
                {Array.from({ length: instance.devicesLength() }, (_, idx) => {
                    const device = instance.devices(idx)!;
                    const name = device.name() ?? `device-${idx}`;
                    return (
                        <DeviceTile
                            key={name}
                            device={device}
                            name={name}
                            rateRow={rateCounters.get(name)}
                            absRow={absoluteCounters.get(name)}
                            trend={rxTrend.get(name) ?? []}
                        />
                    );
                })}
            </div>
        </div>
    );
};
