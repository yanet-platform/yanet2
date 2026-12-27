import type { PdumpConfig } from '@yanet/core/api/pdump';
import type { ParsedPacket } from '@yanet/core/utils';

export interface PdumpConfigInfo {
    name: string;
    config?: PdumpConfig;
}

export interface CapturedPacket {
    id: number;
    timestamp: Date;
    timestampNs: bigint;
    packetLen: number;
    workerIdx: number;
    pipelineIdx: number;
    queue: number;
    deviceId: number;
    parsed: ParsedPacket;
}

export type PacketSortColumn = 'index' | 'time' | 'source' | 'destination' | 'protocol' | 'length';
export type SortDirection = 'asc' | 'desc';

export interface PacketSortState {
    column: PacketSortColumn | null;
    direction: SortDirection;
}
