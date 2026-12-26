import React, { useMemo } from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';
import { usePipelineCounters } from './hooks';
import { PipelineRow } from './PipelineRow';

export interface PipeWallProps {
    instance: InstanceInfo;
    deviceNames: string[];
    pipelineNames: string[];
}

/** Vertical list of pipeline rows with traffic rates and sparklines. */
export const PipeWall: React.FC<PipeWallProps> = ({ instance, deviceNames, pipelineNames }) => {
    const functions = useMemo(() => Array.from({ length: instance.pipelinesLength() }, (_, idx) => {
        const pipeline = instance.pipelines(idx)!;
        return Array.from({ length: pipeline.functionsLength() }, (_, fn) => pipeline.functions(fn));
    }), [instance]);

    const { rates, series } = usePipelineCounters(
        deviceNames,
        pipelineNames,
        deviceNames.length > 0 && pipelineNames.length > 0,
    );

    return (
        <div id="iv-section-pipelines" className="iv-pipe-wall">
            <div className="iv-label iv-pipe-wall__title">
                PIPELINES{' '}
                <span className="iv-label__count">{pipelineNames.length}</span>
            </div>
            <div className="iv-pipe-wall__list iv-scroll">
                {pipelineNames.map((name, idx) => {
                    const rate = rates.get(name);
                    const pps = rate?.pps ?? 0;
                    const trend = series.get(name) ?? [];

                    return (
                        <PipelineRow
                            key={name}
                            name={name}
                            pps={pps}
                            fns={functions[idx]}
                            trend={trend}
                        />
                    );
                })}
            </div>
        </div>
    );
};
