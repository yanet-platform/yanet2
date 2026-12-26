import { Builder, Encoding } from 'flatbuffers';
import * as common from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { DeviceService } from '@yanet/flatbuffers/device';
import * as plain from '@yanet/flatbuffers/devices/plain/controlplane/plainfb/v1';
import { DevicePlainService } from '@yanet/flatbuffers/plain';
import { createService, type CallOptions } from './client';
import { call, decodeString } from './fb';

export interface DeviceId {
    type?: string;
    name?: string;
}

export const deviceIdentity = (device: fb.DeviceInfo | fb.DeviceId) => ({
    type: decodeString(device.type(Encoding.UTF8_BYTES)),
    name: decodeString(device.name(Encoding.UTF8_BYTES)),
});

export interface DevicePipeline {
    name?: string;
    // The editor keeps decimal text until the request is built.
    weight?: string | number;
}

export interface Device {
    input?: DevicePipeline[];
    output?: DevicePipeline[];
}

export interface UpdateDevicePlainRequest {
    name?: string;
    device?: Device;
}

// VLAN device update request/response
export interface UpdateDeviceVlanRequest {
    name?: string;
    device?: Device;
    vlan?: number;
}

export interface UpdateDeviceVlanResponse {}

// VXLAN device update request/response
export interface UpdateDeviceVxlanRequest {
    name?: string;
    device?: Device;
    vni?: number;
    dst_port?: number;
    src_mac?: string;
    dst_mac?: string;
    src_ip?: string;
    dst_ip?: string;
}

export interface UpdateDeviceVxlanResponse {}

// VXLAN device get request/response
export interface GetDeviceVxlanRequest {
    name?: string;
}

export interface GetDeviceVxlanResponse {
    name?: string;
    device?: Device;
    vni?: number;
    dst_port?: number;
    src_mac?: string;
    dst_mac?: string;
    src_ip?: string;
    dst_ip?: string;
}

/** Device type discriminator; the concrete set is owned by the device registry. */
export type DeviceType = string;

const toPipelinePayload = ({ name, weight }: DevicePipeline) => {
    if (weight === undefined) return { name };
    const value = typeof weight === 'string' && /^\d+$/.test(weight) ? Number(weight) : weight;
    if (typeof value !== 'number' || !Number.isInteger(value) || value < 0 || value > 65535) {
        throw new RangeError('Pipeline weight must be an integer from 0 to 65535');
    }
    return { name, weight: value };
};

export const toDevicePayload = (
    inputPipelines: DevicePipeline[],
    outputPipelines: DevicePipeline[],
): Device => ({
    input: inputPipelines.map(toPipelinePayload),
    output: outputPipelines.map(toPipelinePayload),
});

const packDevice = (builder: Builder, device: Device) => {
    const binding = (pipeline: DevicePipeline) => {
        const { name, weight } = toPipelinePayload(pipeline);
        return common.DevicePipeline.createDevicePipeline(builder, builder.createString(name ?? ''), BigInt(weight ?? 0));
    };
    const input = common.Device.createInputVector(builder, (device.input ?? []).map(binding));
    const output = common.Device.createOutputVector(builder, (device.output ?? []).map(binding));
    return common.Device.createDevice(builder, input, output);
};

const vlanService = createService('devices.vlan.controlplane.vlanpb.v1.DeviceVlanService');
const vxlanService = createService('devices.vxlan.controlplane.vxlanpb.v1.DeviceVxlanService');

export const devices = {
    list: (options?: CallOptions): Promise<fb.ListDevicesResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListDevicesRequest.createListDevicesRequest(builder));
        return call(DeviceService.List, builder.asUint8Array(), options);
    },
    updatePlain: async (request: UpdateDevicePlainRequest, options?: CallOptions): Promise<void> => {
        const builder = new Builder();
        const name = builder.createString(request.name ?? '');
        const device = request.device ? packDevice(builder, request.device) : 0;
        plain.UpdateDevicePlainRequest.startUpdateDevicePlainRequest(builder);
        plain.UpdateDevicePlainRequest.addName(builder, name);
        plain.UpdateDevicePlainRequest.addDevice(builder, device);
        builder.finish(plain.UpdateDevicePlainRequest.endUpdateDevicePlainRequest(builder));
        await call(DevicePlainService.UpdateDevice, builder.asUint8Array(), options);
    },
    updateVlan: (request: UpdateDeviceVlanRequest, options?: CallOptions): Promise<UpdateDeviceVlanResponse> => {
        return vlanService.callWithBody<UpdateDeviceVlanResponse>('UpdateDevice', request, options);
    },
    updateVxlan: (request: UpdateDeviceVxlanRequest, options?: CallOptions): Promise<UpdateDeviceVxlanResponse> => {
        return vxlanService.callWithBody<UpdateDeviceVxlanResponse>('UpdateDevice', request, options);
    },
    getVxlan: (request: GetDeviceVxlanRequest, options?: CallOptions): Promise<GetDeviceVxlanResponse> => {
        return vxlanService.callWithBody<GetDeviceVxlanResponse>('GetDevice', request, options);
    },
};
