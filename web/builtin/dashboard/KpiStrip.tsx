import React from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';

export interface KpiStripProps {
    instance: InstanceInfo;
}

/** Compact horizontal strip of device/pipeline/function/module/config counts. */
export const KpiStrip: React.FC<KpiStripProps> = ({ instance }) => {
    return (
        <div className="dash-kpi-counts">
            <div className="dash-kpi-counts__cell">
                <span className="dash-kpi-counts__label">DEVICES</span>
                <span className="dash-kpi-counts__value">{instance.devicesLength()}</span>
            </div>
            <div className="dash-kpi-counts__cell">
                <span className="dash-kpi-counts__label">PIPELINES</span>
                <span className="dash-kpi-counts__value">{instance.pipelinesLength()}</span>
            </div>
            <div className="dash-kpi-counts__cell">
                <span className="dash-kpi-counts__label">FUNCTIONS</span>
                <span className="dash-kpi-counts__value">{instance.functionsLength()}</span>
            </div>
            <div className="dash-kpi-counts__cell">
                <span className="dash-kpi-counts__label">MODULES</span>
                <span className="dash-kpi-counts__value">{instance.dpModulesLength()}</span>
            </div>
            <div className="dash-kpi-counts__cell">
                <span className="dash-kpi-counts__label">CONFIGS</span>
                <span className="dash-kpi-counts__value">{instance.cpConfigsLength()}</span>
            </div>
        </div>
    );
};
