import { createService, type CallOptions, type StreamCallbacks } from './client';
import { ring, type RingRecord } from './ring';

export const PDUMP_RATE_PPS_MAX = 1_000_000;

// Pdump configuration modes (bitmap) - matches dataplane/mode.h
export const PDUMP_MODE = {
    INPUT: 1 << 0,  // 1
    DROP: 1 << 1,   // 2 (called PDUMP_DROPS in C)
} as const;

export interface PdumpConfig {
    filter?: string;
    mode?: number;
    snaplen?: number;
    // Name of the ring object this config captures into.
    //
    // Required on create; absent on an update keeps the bound ring, an
    // explicit empty string is rejected.
    ring_name?: string;
    rate_pps?: number;
}

export interface ListConfigsResponse {
    configs?: string[];
}

export interface ShowConfigResponse {
    config?: PdumpConfig;
}

// Callbacks of a capture, the stream of the ring a config captures into.
export interface CaptureCallbacks extends StreamCallbacks<RingRecord> {
    // Called with the name of the ring the config gave, before the stream opens.
    onRing?: (ring: string) => void;
}

const pdumpService = createService('modules.pdump.controlplane.pdumppb.v1.PdumpService');

export const pdumpApi = {
    listConfigs: (options?: CallOptions): Promise<ListConfigsResponse> => {
        return pdumpService.call<ListConfigsResponse>('ListConfigs', options);
    },

    showConfig: (name: string, options?: CallOptions): Promise<ShowConfigResponse> => {
        return pdumpService.callWithBody<ShowConfigResponse>('ShowConfig', { name }, options);
    },

    setConfig: (
        name: string,
        config: PdumpConfig,
        options?: CallOptions
    ): Promise<void> => {
        if (config.rate_pps !== undefined && (!Number.isInteger(config.rate_pps) || config.rate_pps < 0 || config.rate_pps > PDUMP_RATE_PPS_MAX)) {
            return Promise.reject(new Error(`Rate must be an integer between 0 and ${PDUMP_RATE_PPS_MAX}`));
        }
        return pdumpService.callWithBody<void>(
            'SetConfig',
            { name, config },
            options
        );
    },

    // Streams the packets a config captures into its ring.
    //
    // The ring service does the reading; the config only names the ring,
    // and names it to the caller before the stream opens. A config that
    // cannot be shown is reported through the callbacks and opens no
    // stream. An aborted signal ends the lookup silently, as it ends an
    // open stream.
    readCapture: (
        name: string,
        callbacks: CaptureCallbacks,
        signal?: AbortSignal
    ): void => {
        pdumpService
            .callWithBody<ShowConfigResponse>('ShowConfig', { name }, { signal })
            .then(async (response) => {
                if (signal?.aborted) return;
                const ringName = response.config?.ring_name ?? '';
                callbacks.onRing?.(ringName);
                for await (const batch of ring.readRecords(ringName, { signal })) {
                    const count = batch.recordsLength();
                    for (let idx = 0; idx < count; idx++) {
                        if (signal?.aborted) return;
                        callbacks.onMessage(batch.records(idx)!);
                    }
                }
                if (!signal?.aborted) callbacks.onEnd?.();
            })
            .catch((error: unknown) => {
                if (signal?.aborted) return;
                callbacks.onError?.(error instanceof Error ? error : new Error(String(error)));
            });
    },

    deleteConfig: (name: string, options?: CallOptions): Promise<void> => {
        return pdumpService.callWithBody<void>('DeleteConfig', { name }, options);
    },
};

// Helper to parse mode bitmap to array of mode names
export const parseModeFlags = (mode: number): string[] => {
    const modes: string[] = [];
    if (mode & PDUMP_MODE.INPUT) modes.push('INPUT');
    if (mode & PDUMP_MODE.DROP) modes.push('DROP');
    return modes;
};

// Helper to convert mode array to bitmap
export const modeFlagsToNumber = (modes: string[]): number => {
    let result = 0;
    if (modes.includes('INPUT')) result |= PDUMP_MODE.INPUT;
    if (modes.includes('DROP')) result |= PDUMP_MODE.DROP;
    return result;
};
