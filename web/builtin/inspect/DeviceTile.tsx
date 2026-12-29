import React, { useMemo } from 'react';
import type { DeviceInfo } from '@yanet/core/api/inspect';
import type { DeviceCounterData, DeviceAbsoluteData } from '@yanet/core/hooks';
import { Sparkline } from './Sparkline';
import { IconPort, IconTag } from './icons';
import { fmtBps, fmtPps } from './formatters';

export interface DeviceTileProps {
    device: DeviceInfo;
    name: string;
    rateRow: DeviceCounterData | undefined;
    absRow: DeviceAbsoluteData | undefined;
    trend: number[];
}

/** Single device card in the DeviceWall grid. */
export const DeviceTile: React.FC<DeviceTileProps> = ({ device, name, rateRow, absRow, trend }) => {
    const kind = device.logical() ? 'logical' : 'plain';

    const status = useMemo((): 'ok' | 'idle' => {
        if (!absRow) return 'idle';
        return absRow.inputRx.packets > 0 || absRow.outputTx.packets > 0 ? 'ok' : 'idle';
    }, [absRow]);

    const accentColor = kind === 'logical' ? 'var(--iv-link)' : 'var(--iv-accent)';
    const borderColor = status === 'ok' ? accentColor : 'var(--iv-dim)';

    return (
        <div
            className="iv-device-tile"
            style={{ borderLeftColor: borderColor }}
        >
            <div className="iv-device-tile__header">
                <span style={{ color: accentColor, display: 'flex', alignItems: 'center' }}>
                    {kind === 'logical' ? <IconTag size={11} /> : <IconPort size={11} />}
                </span>
                <span className="iv-device-tile__name">{name}</span>
                <span
                    className="iv-dot"
                    style={{ background: status === 'ok' ? 'var(--iv-ok)' : 'var(--iv-idle)' }}
                />
            </div>
            <div className="iv-device-tile__rates">
                <span className="iv-device-tile__pps">{fmtPps(rateRow?.inputRx?.pps ?? 0)}</span>
                <span className="iv-device-tile__bps">{fmtBps(rateRow?.inputRx?.bps ?? 0)}bps</span>
            </div>
            <Sparkline
                data={trend}
                w={132}
                h={16}
                color={kind === 'logical' ? 'var(--iv-link)' : 'var(--iv-accent)'}
                fill
                responsive
            />
        </div>
    );
};
