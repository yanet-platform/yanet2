import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { API } from '@yanet/core/api';
import { toaster } from '@yanet/core/utils';
import { DevicePipeline } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { ShowDeviceVlanResponse } from '@yanet/flatbuffers/devices/vlan/controlplane/vlanfb/v1';
import { useDeviceData } from './hooks';

afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
});

const mockInspect = (type: string, beforeSelection = false) => {
    const builder = new Builder();
    const input = DevicePipeline.createDevicePipeline(builder, builder.createString('\uFEFFin'), 1n, false);
    const output = DevicePipeline.createDevicePipeline(builder, builder.createString('\uFEFFout'), beforeSelection ? 0n : 2n, beforeSelection);
    const device = fb.DeviceInfo.createDeviceInfo(
        builder, builder.createString(type), builder.createString('\uFEFFport'),
        fb.DeviceInfo.createInputPipelinesVector(builder, [input]),
        fb.DeviceInfo.createOutputPipelinesVector(builder, [output]), 7,
    );
    const devices = fb.InstanceInfo.createDevicesVector(builder, [device]);
    fb.InstanceInfo.startInstanceInfo(builder);
    fb.InstanceInfo.addDevices(builder, devices);
    builder.finish(fb.InspectResponse.createInspectResponse(builder, fb.InstanceInfo.endInstanceInfo(builder)));
    vi.spyOn(API.inspect, 'inspect').mockResolvedValue(fb.InspectResponse.getRootAsInspectResponse(builder.dataBuffer()));
};

const vlanResponse = (id: number) => {
    const builder = new Builder();
    ShowDeviceVlanResponse.startShowDeviceVlanResponse(builder);
    ShowDeviceVlanResponse.addVlan(builder, id);
    builder.finish(ShowDeviceVlanResponse.endShowDeviceVlanResponse(builder));
    return ShowDeviceVlanResponse.getRootAsShowDeviceVlanResponse(builder.dataBuffer());
};

describe('Device pipeline editor', () => {
    it('keeps leading U+FEFF in the device and both pipeline names when changing a weight', async () => {
        mockInspect('plain', true);
        const update = vi.spyOn(API.devices, 'updatePlain').mockResolvedValue(undefined);
        vi.spyOn(toaster, 'success').mockImplementation(() => {});

        const { result } = renderHook(useDeviceData);
        await waitFor(() => expect(result.current.devices).toHaveLength(1));
        const [current] = result.current.devices;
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
                output: [{ name: '\uFEFFout', weight: '0', beforeSelection: true }],
            },
        });
        expect(result.current.devices[0].inputPipelines[0].weight).toBe('3');
    });

    it.each([0, 4094])('preserves VLAN ID %i when only the weight changes', async vlanId => {
        mockInspect('vlan');
        const show = vi.spyOn(API.devices, 'showVlan').mockResolvedValue(vlanResponse(vlanId));
        const update = vi.spyOn(API.devices, 'updateVlan').mockResolvedValue(undefined);
        vi.spyOn(toaster, 'success').mockImplementation(() => {});

        const { result } = renderHook(useDeviceData);
        await waitFor(() => expect(result.current.devices).toHaveLength(1));
        const [current] = result.current.devices;
        await act(() => result.current.loadDeviceExt(current));
        expect(show).toHaveBeenCalledWith('\uFEFFport');
        expect(result.current.devices[0].isDirty).toBe(false);
        act(() => result.current.updateDevice('\uFEFFport', {
            inputPipelines: [{ ...current.inputPipelines[0], weight: '3' }],
        }));
        await act(async () => {
            expect(await result.current.saveDevice(result.current.devices[0])).toBe(true);
        });
        expect(update).toHaveBeenCalledWith({
            name: '\uFEFFport',
            vlan: vlanId,
            device: {
                input: [{ name: '\uFEFFin', weight: '3' }],
                output: [{ name: '\uFEFFout', weight: '2' }],
            },
        });
    });

    it('ignores a VID read that completes after a registry reload', async () => {
        mockInspect('vlan');
        let resolve!: (response: ShowDeviceVlanResponse) => void;
        const promise = new Promise<ShowDeviceVlanResponse>(done => { resolve = done; });
        vi.spyOn(API.devices, 'showVlan').mockReturnValueOnce(promise).mockResolvedValue(vlanResponse(4094));
        const { result } = renderHook(useDeviceData);
        await waitFor(() => expect(result.current.devices).toHaveLength(1));

        const pending = result.current.loadDeviceExt(result.current.devices[0]);
        await act(() => result.current.reloadDevices());
        await act(() => result.current.loadDeviceExt(result.current.devices[0]));
        await act(async () => {
            resolve(vlanResponse(0));
            await pending;
        });
        expect(result.current.devices[0].ext.vlan).toEqual({ vlanId: 4094 });
        expect(result.current.getServerDevice('\uFEFFport')?.ext.vlan).toEqual({ vlanId: 4094 });
    });

    it('refuses to save a VLAN with unknown settings after a failed read', async () => {
        mockInspect('vlan');
        vi.spyOn(API.devices, 'showVlan').mockRejectedValue(new Error('unavailable'));
        const update = vi.spyOn(API.devices, 'updateVlan').mockResolvedValue(undefined);
        vi.spyOn(toaster, 'error').mockImplementation(() => {});
        const { result } = renderHook(useDeviceData);
        await waitFor(() => expect(result.current.devices).toHaveLength(1));
        const [device] = result.current.devices;
        await expect(result.current.loadDeviceExt(device)).rejects.toThrow('unavailable');
        expect(await result.current.saveDevice(device)).toBe(false);
        expect(update).not.toHaveBeenCalled();
    });
});
