import React, { useCallback, useMemo } from 'react';
import { IconPlus, IconTrash } from './components/Icons';
import type { DevicePipeline } from '@yanet/core/api/devices';
import type { PipelineId } from '@yanet/core/api/pipelines';

export interface PipelineTableProps {
    pipelineLabel: string;
    pipelines: DevicePipeline[];
    availablePipelines: PipelineId[];
    loadingPipelines?: boolean;
    color?: string;
    onChange: (pipelines: DevicePipeline[]) => void;
}

export const PipelineTable: React.FC<PipelineTableProps> = ({
    pipelineLabel,
    pipelines,
    availablePipelines,
    loadingPipelines = false,
    color = 'var(--teal)',
    onChange,
}) => {
    const pipelineOptions = useMemo(() => (
        availablePipelines.filter(p => p.name).map(p => p.name || '')
    ), [availablePipelines]);

    const handlePipelineChange = useCallback((index: number, value: string) => {
        const next = [...pipelines];
        next[index] = { ...next[index], name: value };
        onChange(next);
    }, [pipelines, onChange]);

    const handleWeightChange = useCallback((index: number, raw: string) => {
        if (!/^\d{0,20}$/.test(raw)) return;
        const weight = BigInt(raw);
        if (weight > (1n << 64n) - 1n) return;
        const next = [...pipelines];
        next[index] = { ...next[index], weight: weight.toString() };
        onChange(next);
    }, [pipelines, onChange]);

    const handleRemove = useCallback((index: number) => {
        onChange(pipelines.filter((_, i) => i !== index));
    }, [pipelines, onChange]);

    const handleAdd = useCallback(() => {
        const firstName = pipelineOptions[0] || '';
        onChange([...pipelines, { name: firstName, weight: '1' }]);
    }, [pipelines, pipelineOptions, onChange]);

    return (
        <div className="dv-pipe-col">
            <div className="dv-pipe-hd">
                <span className="dv-pipe-hd-title">{pipelineLabel}</span>
                <span className="dv-pipe-hd-weight">Weight</span>
                <button
                    className="dv-pipe-add"
                    onClick={handleAdd}
                    disabled={loadingPipelines || pipelineOptions.length === 0}
                >
                    <IconPlus size={12} /> Add
                </button>
            </div>

            {pipelines.length === 0 ? (
                <div className="dv-pipe-empty">No {pipelineLabel.toLowerCase()} pipelines attached.</div>
            ) : (
                pipelines.map((pipe, idx) => (
                    <div key={idx} className="dv-pipe-row">
                        <div className="dv-pipe-select">
                            <span className="dv-pipe-tag" style={{ color }}>fn:</span>
                            <select
                                value={pipe.name || ''}
                                onChange={e => handlePipelineChange(idx, e.target.value)}
                                disabled={loadingPipelines}
                            >
                                {pipelineOptions.map(name => (
                                    <option key={name} value={name}>{name}</option>
                                ))}
                                {pipe.name && !pipelineOptions.includes(pipe.name) && (
                                    <option value={pipe.name}>{pipe.name}</option>
                                )}
                            </select>
                        </div>
                        <input
                            className="dv-pipe-weight mono"
                            type="text"
                            inputMode="numeric"
                            value={pipe.weight ?? '0'}
                            onChange={e => handleWeightChange(idx, e.target.value)}
                        />
                        <button
                            className="dv-pipe-del"
                            onClick={() => handleRemove(idx)}
                            title="Remove pipeline"
                        >
                            <IconTrash size={13} />
                        </button>
                    </div>
                ))
            )}
        </div>
    );
};
