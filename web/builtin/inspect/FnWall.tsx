import React, { useMemo } from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';
import { useFunctionCounters } from './hooks';
import { FunctionTile } from './FunctionTile';

export interface FnWallProps {
    instance: InstanceInfo;
    deviceNames: string[];
    pipelineNames: string[];
}

/** 4-column grid of function tiles with traffic rates. */
export const FnWall: React.FC<FnWallProps> = ({ instance, deviceNames, pipelineNames }) => {
    const functionNames = useMemo(() => Array.from(
        { length: instance.functionsLength() },
        (_, idx) => instance.functions(idx)!.name() ?? `fn-${idx}`,
    ), [instance]);

    const { rates, series } = useFunctionCounters(
        deviceNames,
        pipelineNames,
        functionNames,
        deviceNames.length > 0 && pipelineNames.length > 0 && functionNames.length > 0,
    );

    const activeCount = useMemo(() => {
        let count = 0;
        for (const name of functionNames) {
            if ((rates.get(name)?.pps ?? 0) > 0) count += 1;
        }
        return count;
    }, [functionNames, rates]);

    const idleCount = functionNames.length - activeCount;

    return (
        <div id="iv-section-functions" className="iv-fn-wall">
            <div className="iv-fn-wall__header iv-label">
                <span>
                    FUNCTIONS{' '}
                    <span className="iv-label__count">{functionNames.length}</span>
                    <span className="iv-label__sub">
                        {' '}{activeCount} active · {idleCount} idle
                    </span>
                </span>
            </div>
            <div className="iv-fn-wall__grid iv-scroll">
                {functionNames.map((name) => {
                    const rate = rates.get(name);
                    const pps = rate?.pps ?? 0;
                    const trend = series.get(name) ?? [];

                    return (
                        <FunctionTile
                            key={name}
                            name={name}
                            pps={pps}
                            trend={trend}
                        />
                    );
                })}
            </div>
        </div>
    );
};
