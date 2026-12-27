import { Builder, Encoding } from 'flatbuffers';
import * as fb from '@yanet/flatbuffers/modules/pdump/controlplane/pdumpfb/v1';
import { PdumpService } from '@yanet/flatbuffers/pdump';
import type { CallOptions, StreamCallbacks } from './client';
import { call, decodeString } from './fb';
import { ring, type RingRecord } from './ring';

export const PDUMP_RATE_PPS_MAX = 1_000_000n;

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
    rate_pps?: bigint;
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

const getConfig = async (name: string, options?: CallOptions): Promise<fb.Config> => {
    const builder = new Builder();
    builder.finish(fb.ShowConfigRequest.createShowConfigRequest(builder, builder.createString(name)));
    const response = await call(PdumpService.ShowConfig, builder.asUint8Array(), options);
    const config = response.config();
    if (!config) throw new Error('Missing capture configuration');
    return config;
};

const uint32 = (value?: number): number | null => {
    if (value === undefined) return null;
    if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) throw new RangeError('Invalid mode or snapshot length');
    return value;
};

export const pdumpApi = {
    listConfigs: async (options?: CallOptions): Promise<ListConfigsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListConfigsRequest.createListConfigsRequest(builder));
        const response = await call(PdumpService.ListConfigs, builder.asUint8Array(), options);
        const configs = Array.from({ length: response.configsLength() }, (_, idx) =>
            decodeString(response.configs(idx, Encoding.UTF8_BYTES)));
        return { configs };
    },

    showConfig: async (name: string, options?: CallOptions): Promise<ShowConfigResponse> => {
        const config = await getConfig(name, options);
        return {
            config: {
                filter: decodeString(config.filter(Encoding.UTF8_BYTES)),
                mode: config.mode() ?? undefined,
                snaplen: config.snaplen() ?? undefined,
                ring_name: decodeString(config.ringName(Encoding.UTF8_BYTES)),
                rate_pps: config.ratePps() ?? undefined,
            },
        };
    },

    setConfig: async (name: string, config: PdumpConfig, options?: CallOptions): Promise<void> => {
        const { filter, mode, snaplen, ring_name: ringName, rate_pps: rate } = config;
        if (rate !== undefined && (rate < 0n || rate > PDUMP_RATE_PPS_MAX)) {
            throw new RangeError(`Rate must be an integer between 0 and ${PDUMP_RATE_PPS_MAX}`);
        }
        const builder = new Builder();
        const target = builder.createString(name);
        const settings = fb.Config.createConfig(builder,
            filter === undefined ? 0 : builder.createString(filter),
            uint32(mode), uint32(snaplen),
            ringName === undefined ? 0 : builder.createString(ringName),
            rate ?? null);
        fb.SetConfigRequest.startSetConfigRequest(builder);
        fb.SetConfigRequest.addName(builder, target);
        fb.SetConfigRequest.addConfig(builder, settings);
        builder.finish(fb.SetConfigRequest.endSetConfigRequest(builder));
        await call(PdumpService.SetConfig, builder.asUint8Array(), options);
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
        getConfig(name, { signal })
            .then(async (config) => {
                if (signal?.aborted) return;
                const ringName = decodeString(config.ringName(Encoding.UTF8_BYTES));
                if (!ringName) throw new Error('Missing capture ring');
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

    deleteConfig: async (name: string, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        builder.finish(fb.DeleteConfigRequest.createDeleteConfigRequest(builder, builder.createString(name)));
        await call(PdumpService.DeleteConfig, builder.asUint8Array(), options);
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
