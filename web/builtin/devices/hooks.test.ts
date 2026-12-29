import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { API } from '@yanet/core/api';
import { toaster } from '@yanet/core/utils';
import { DevicePipeline } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { useDeviceData } from './hooks';

afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
});

const mockInspect = (type: string) => {
    const builder = new Builder();
    const input = DevicePipeline.createDevicePipeline(builder, builder.createString('\uFEFFin'), 1n);
    const output = DevicePipeline.createDevicePipeline(builder, builder.createString('\uFEFFout'), 2n);
    const device = fb.DeviceInfo.createDeviceInfo(
        builder, builder.createString(type), builder.createString('\uFEFFport'),
        fb.DeviceInfo.createInputPipelinesVector(builder, [input]),
        fb.DeviceInfo.createOutputPipelinesVector(builder, [output]), 7, true,
    );
    const devices = fb.InstanceInfo.createDevicesVector(builder, [device]);
    fb.InstanceInfo.startInstanceInfo(builder);
    fb.InstanceInfo.addDevices(builder, devices);
    builder.finish(fb.InspectResponse.createInspectResponse(builder, fb.InstanceInfo.endInstanceInfo(builder)));
    vi.spyOn(API.inspect, 'inspect').mockResolvedValue(fb.InspectResponse.getRootAsInspectResponse(builder.dataBuffer()));
};

describe('Device pipeline editor', () => {
    it('keeps leading U+FEFF in the device and both pipeline names when changing a weight', async () => {
        mockInspect('plain');
        const update = vi.spyOn(API.devices, 'updatePlain').mockResolvedValue(undefined);
        vi.spyOn(toaster, 'success').mockImplementation(() => {});

        const { result } = renderHook(useDeviceData);
        await waitFor(() => expect(result.current.devices).toHaveLength(1));
        const [current] = result.current.devices;
        expect(current.logical).toBe(true);
        act(() => result.current.updateDevice('\uFEFFport', {
            inputPipelines: [{ ...current.inputPipelines[0], weight: '3' }],
        }));
        await act(async () => {
            await result.current.saveDevice(result.current.devices[0]);
        });
        expect(update).toHaveBeenCalledWith({
            name: '\uFEFFport',
            device: {
                input: [{ name: '\uFEFFin', weight: '3' }],
                output: [{ name: '\uFEFFout', weight: '2' }],
            },
        });
        expect(result.current.devices[0].inputPipelines[0].weight).toBe('3');
    });
});
