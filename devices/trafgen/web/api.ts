import { Builder } from 'flatbuffers';
import type { PacketRow } from '@yanet/core/components/packet';
import { parsePacket } from '@yanet/core/utils/packetParser';
import type { CallOptions } from '@yanet/core/api/client';
import { packDevice, type Device } from '@yanet/core/api/devices';
import { call } from '@yanet/core/api/fb';
import * as fb from '@yanet/flatbuffers/devices/trafgen/controlplane/trafgenfb/v1';
import { TrafgenService } from '@yanet/flatbuffers/trafgen';

export const trafgen = {
    updateDevice: async (name: string, device: Device, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        const key = builder.createString(name);
        const bindings = packDevice(builder, device);
        fb.UpdateDeviceRequest.startUpdateDeviceRequest(builder);
        fb.UpdateDeviceRequest.addName(builder, key);
        fb.UpdateDeviceRequest.addDevice(builder, bindings);
        builder.finish(fb.UpdateDeviceRequest.endUpdateDeviceRequest(builder));
        await call(TrafgenService.UpdateDevice, builder.asUint8Array(), options);
    },
    listConfigs: (options?: CallOptions): Promise<fb.ListConfigsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListConfigsRequest.createListConfigsRequest(builder));
        return call(TrafgenService.ListConfigs, builder.asUint8Array(), options);
    },
    showConfig: (name: string, options?: CallOptions): Promise<fb.ShowConfigResponse> => {
        const builder = new Builder();
        builder.finish(fb.ShowConfigRequest.createShowConfigRequest(builder, builder.createString(name)));
        return call(TrafgenService.ShowConfig, builder.asUint8Array(), options);
    },
    showPackets: (name: string, options?: CallOptions): Promise<fb.ShowPacketsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ShowPacketsRequest.createShowPacketsRequest(builder, builder.createString(name)));
        return call(TrafgenService.ShowPackets, builder.asUint8Array(), options);
    },
    uploadPcap: async (name: string, pcap: Uint8Array, options?: CallOptions): Promise<void> => {
        const encoded = new TextEncoder().encode(name);
        const builder = new Builder(pcap.length + encoded.length + 64);
        const key = builder.createString(encoded);
        const data = builder.createByteVector(pcap);
        builder.finish(fb.UploadPcapRequest.createUploadPcapRequest(builder, key, data));
        await call(TrafgenService.UploadPcap, builder.asUint8Array(), options);
    },
    setRate: async (name: string, rate: bigint, options?: CallOptions): Promise<void> => {
        if (rate < 0n || rate > maxRate) throw new RangeError('Rate must fit an unsigned 64-bit integer');
        const builder = new Builder();
        builder.finish(fb.SetRateRequest.createSetRateRequest(builder, builder.createString(name), rate));
        await call(TrafgenService.SetRate, builder.asUint8Array(), options);
    },
};

export const maxRate = (1n << 64n) - 1n;

/** Parse each frame directly from the verified response in capture order. */
export const framesToPackets = (response: fb.ShowPacketsResponse): PacketRow[] => {
    const packet = new fb.Packet();
    return Array.from({ length: response.packetsLength() }, (_, id) => {
        const data = response.packets(id, packet)?.dataArray();
        return { id, parsed: parsePacket(data ?? new Uint8Array()) };
    });
};
