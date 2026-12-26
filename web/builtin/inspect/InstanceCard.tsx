import React, { useMemo } from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';
import { HudHero } from './HudHero';
import { DeviceWall } from './DeviceWall';
import { ModuleStrip } from './ModuleStrip';
import { SystemAgents } from './SystemAgents';
import { PipeWall } from './PipeWall';
import { FnWall } from './FnWall';
import { useInstanceData } from '../_shared/useInstanceData';

export interface InstanceCardProps {
    instance: InstanceInfo;
}

/** Root HUD layout for a single YANET instance. */
export const InstanceCard: React.FC<InstanceCardProps> = ({ instance }) => {
    const { deviceNames, rateCounters, absoluteCounters, sourceDeviceNames, usage, memTotals } = useInstanceData(instance);
    const pipelineNames = useMemo(() => Array.from(
        { length: instance.pipelinesLength() },
        (_, idx) => instance.pipelines(idx)!.name() ?? `pipeline-${idx}`,
    ), [instance]);

    return (
        <div className="iv-instance">
            <HudHero
                instance={instance}
                rateCounters={rateCounters}
                sourceDeviceNames={sourceDeviceNames}
                memTotals={memTotals}
            />
            <DeviceWall
                instance={instance}
                rateCounters={rateCounters}
                absoluteCounters={absoluteCounters}
            />
            <ModuleStrip instance={instance} usage={usage} />
            <SystemAgents instance={instance} usage={usage} />
            <div className="iv-row">
                <PipeWall instance={instance} deviceNames={deviceNames} pipelineNames={pipelineNames} />
                <FnWall instance={instance} deviceNames={deviceNames} pipelineNames={pipelineNames} />
            </div>
        </div>
    );
};
