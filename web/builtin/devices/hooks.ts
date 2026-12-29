import { Encoding } from 'flatbuffers';
import { useState, useCallback, useEffect, useRef } from 'react';
import { API, pipelineNames } from '@yanet/core/api';
import { deviceIdentity, type DeviceType } from '@yanet/core/api/devices';
import { decodeString } from '@yanet/core/api/fb';
import type { DeviceInfo } from '@yanet/core/api/inspect';
import { deviceTypeManifest } from '@yanet/core/registry';
import { toaster } from '@yanet/core/utils';
import type { LocalDevice } from './types';

export interface UseDeviceDataResult {
    devices: LocalDevice[];
    loading: boolean;
    error: string | null;
    reloadDevices: () => Promise<void>;
    createDevice: (name: string, type: DeviceType) => void;
    updateDevice: (deviceName: string, updates: Partial<LocalDevice>) => void;
    saveDevice: (device: LocalDevice) => Promise<boolean>;
    loadPipelineList: () => Promise<string[]>;
    loadDeviceExt: (device: LocalDevice) => Promise<void>;
    getServerDevice: (name: string) => LocalDevice | null;
}

// Returns true when two devices have equal type and pipeline arrays in order.
//
// Type-specific ext is compared separately by each type's extDirty hook.
const pipelinesEqual = (a: LocalDevice, b: LocalDevice): boolean => {
    if (a.type !== b.type) return false;
    if (a.inputPipelines.length !== b.inputPipelines.length) return false;
    if (a.outputPipelines.length !== b.outputPipelines.length) return false;
    for (let idx = 0; idx < a.inputPipelines.length; idx++) {
        const pa = a.inputPipelines[idx];
        const pb = b.inputPipelines[idx];
        if (pa.name !== pb.name || String(pa.weight) !== String(pb.weight)
            || Boolean(pa.beforeSelection) !== Boolean(pb.beforeSelection)) return false;
    }
    for (let idx = 0; idx < a.outputPipelines.length; idx++) {
        const pa = a.outputPipelines[idx];
        const pb = b.outputPipelines[idx];
        if (pa.name !== pb.name || String(pa.weight) !== String(pb.weight)
            || Boolean(pa.beforeSelection) !== Boolean(pb.beforeSelection)) return false;
    }
    return true;
};

// Recompute the dirty flag across pipelines and the type-specific ext.
const computeDirty = (device: LocalDevice, snapshot: LocalDevice | undefined): boolean => {
    if (device.isNew || !snapshot || !pipelinesEqual(device, snapshot)) {
        return true;
    }
    return deviceTypeManifest(device.type)?.extDirty?.(device, snapshot) ?? false;
};

const deviceInfoToLocal = (info: DeviceInfo): LocalDevice => {
    const id = deviceIdentity(info);
    return {
        id,
        type: id.type,
        inputPipelines: Array.from({ length: info.inputPipelinesLength() }, (_, idx) => {
            const pipeline = info.inputPipelines(idx)!;
            return {
                name: decodeString(pipeline.name(Encoding.UTF8_BYTES)),
                weight: pipeline.weight().toString(),
                ...(pipeline.beforeSelection() && { beforeSelection: true }),
            };
        }),
        outputPipelines: Array.from({ length: info.outputPipelinesLength() }, (_, idx) => {
            const pipeline = info.outputPipelines(idx)!;
            return {
                name: decodeString(pipeline.name(Encoding.UTF8_BYTES)),
                weight: pipeline.weight().toString(),
                ...(pipeline.beforeSelection() && { beforeSelection: true }),
            };
        }),
        isNew: false,
        isDirty: false,
        loaded: !deviceTypeManifest(id.type)?.loadData,
        ext: {},
    };
};

/**
 * Hook for managing device data and API interactions.
 * Maintains a server-side snapshot map used by the diff modal.
 */
export const useDeviceData = (): UseDeviceDataResult => {
    const [devices, setDevices] = useState<LocalDevice[]>([]);
    const [loading, setLoading] = useState(true);
    const [error, setError] = useState<string | null>(null);
    const serverSnapshotRef = useRef<Map<string, LocalDevice>>(new Map());

    const loadDevices = useCallback(async (): Promise<void> => {
        setLoading(true);
        setError(null);

        try {
            const instance = (await API.inspect.inspect()).instanceInfo();
            const loadedDevices = instance
                ? Array.from({ length: instance.devicesLength() }, (_, idx) => deviceInfoToLocal(instance.devices(idx)!))
                : [];

            const snapshot = new Map<string, LocalDevice>();
            for (const d of loadedDevices) {
                if (d.id.name) {
                    snapshot.set(d.id.name, d);
                }
            }
            serverSnapshotRef.current = snapshot;

            setDevices(loadedDevices);
        } catch (err) {
            const message = err instanceof Error ? err.message : 'Failed to load devices';
            setError(message);
            toaster.error('devices-load-error', 'Failed to load devices', err);
        } finally {
            setLoading(false);
        }
    }, []);

    useEffect(() => {
        loadDevices();
    }, [loadDevices]);

    const createDevice = useCallback((name: string, type: DeviceType): void => {
        const extDefaults = deviceTypeManifest(type)?.createDefaults?.();
        const newDevice: LocalDevice = {
            id: { type, name },
            type,
            inputPipelines: [],
            outputPipelines: [],
            isNew: true,
            isDirty: true,
            loaded: true,
            ext: extDefaults ? { [type]: extDefaults } : {},
        };

        setDevices(prev => [...prev, newDevice]);
    }, []);

    const updateDevice = useCallback((
        deviceName: string,
        updates: Partial<LocalDevice>
    ): void => {
        setDevices(prev => prev.map(device => {
            if (device.id.name === deviceName) {
                const updated = { ...device, ...updates };
                const snapshot = serverSnapshotRef.current.get(deviceName);
                return { ...updated, isDirty: computeDirty(updated, snapshot) };
            }
            return device;
        }));
    }, []);

    // The device list omits type-specific settings. Load them into both the
    // editor and its baseline so opening a device preserves pending edits.
    const loadDeviceExt = useCallback(async (device: LocalDevice): Promise<void> => {
        const manifest = deviceTypeManifest(device.type);
        if (!manifest?.loadData || device.loaded) {
            return;
        }

        const name = device.id.name || '';
        const snapshot = serverSnapshotRef.current.get(name);
        if (!snapshot) return;
        const ext = await manifest.loadData(device);
        // Ignore an old response after a reload or a newer successful read.
        if (serverSnapshotRef.current.get(name) !== snapshot) return;

        const newSnapshot: LocalDevice = {
            ...snapshot,
            ext: { ...snapshot.ext, [device.type]: ext },
            loaded: true,
        };
        serverSnapshotRef.current = new Map(serverSnapshotRef.current).set(name, newSnapshot);

        setDevices(prev => prev.map(d => {
            if (d.id.name !== name) return d;
            const next: LocalDevice = {
                ...d,
                ext: { ...d.ext, [device.type]: ext },
                loaded: true,
            };
            return { ...next, isDirty: computeDirty(next, newSnapshot) };
        }));
    }, []);

    const saveDevice = useCallback(async (
        device: LocalDevice
    ): Promise<boolean> => {
        const name = device.id.name || '';
        const manifest = deviceTypeManifest(device.type);
        if (!manifest) {
            toaster.error('device-save-error', `Unknown device type "${device.type}"`);
            return false;
        }

        try {
            const snapshot = serverSnapshotRef.current.get(name);
            const ext = await manifest.save(device, snapshot);

            const savedDevice: LocalDevice = {
                ...device,
                isDirty: false,
                isNew: false,
                loaded: true,
                ext: { ...device.ext, [device.type]: ext },
            };
            if (name) {
                serverSnapshotRef.current = new Map(serverSnapshotRef.current).set(name, savedDevice);
            }
            setDevices(prev => prev.map(d => (d.id.name === name ? savedDevice : d)));

            toaster.success('device-save-success', `Device "${name}" saved`);
            return true;
        } catch (err) {
            toaster.error('device-save-error', `Failed to save device "${name}"`, err);
            return false;
        }
    }, []);

    const loadPipelineList = useCallback(async (): Promise<string[]> => {
        try {
            return pipelineNames(await API.pipelines.list()).filter(Boolean);
        } catch (err) {
            toaster.error('pipeline-list-error', 'Failed to load pipeline list', err);
            return [];
        }
    }, []);

    const getServerDevice = useCallback((name: string): LocalDevice | null => {
        return serverSnapshotRef.current.get(name) ?? null;
    }, []);

    return {
        devices,
        loading,
        error,
        reloadDevices: loadDevices,
        createDevice,
        updateDevice,
        saveDevice,
        loadPipelineList,
        loadDeviceExt,
        getServerDevice,
    };
};
