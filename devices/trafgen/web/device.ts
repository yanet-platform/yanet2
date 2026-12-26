import './trafgen.scss';
import type { PacketRow } from '@yanet/core/components/packet';
import type { BaseDevice, DeviceTypeManifest } from '@yanet/core/registry';
import { framesToPackets, trafgen } from './api';
import { trafgenExt } from './types';
import { IconGenerator } from './icon';

const loadData = async (device: BaseDevice): Promise<Record<string, unknown>> => {
    const name = device.id.name ?? '';
    let ratePps = '0';
    let framePackets: PacketRow[] = [];
    let truncated = false;
    try {
        const [cfg, pkts] = await Promise.all([
            trafgen.showConfig(name),
            trafgen.showPackets(name),
        ]);
        ratePps = cfg.ratePps().toString();
        framePackets = framesToPackets(pkts);
        truncated = pkts.truncated();
    } catch {
        // No server-side config yet; fall through with the empty defaults.
    }
    return { ratePps, framePackets, truncated };
};

// Persists only the pipeline assignments. Rate and pcap are applied live from
// the detail panel through their own API calls, independent of Save.
const save = async (
    device: BaseDevice,
    snapshot: BaseDevice | undefined,
): Promise<Record<string, unknown>> => {
    const name = device.id.name ?? '';
    const ext = trafgenExt(device);

    const pipelinesDirty = device.isNew || !snapshot
        || JSON.stringify(device.inputPipelines) !== JSON.stringify(snapshot.inputPipelines)
        || JSON.stringify(device.outputPipelines) !== JSON.stringify(snapshot.outputPipelines);

    if (pipelinesDirty) {
        await trafgen.updateDevice(name, { input: device.inputPipelines, output: device.outputPipelines });
    }

    return {
        ratePps: ext.ratePps,
        framePackets: ext.framePackets,
        truncated: ext.truncated,
    };
};

export const deviceType: DeviceTypeManifest = {
    type: 'trafgen',
    label: 'Generator',
    pluralLabel: 'Generators',
    navOrder: 30,
    icon: IconGenerator,
    accentColor: '#e8a13c',
    kindTag: () => 'GENERATOR',
    typeDescription: 'generator (trafgen)',
    trafficSource: true,
    generator: true,
    rowSubtitle: () => 'generator · —',
    propertyRows: (device) => {
        const ext = trafgenExt(device);
        return [
            { label: 'Rate', value: `${ext.ratePps} pps`, mono: true },
            { label: 'Frames', value: String(ext.framePackets.length), mono: true },
        ];
    },
    createDefaults: () => ({
        ratePps: '0',
        framePackets: [],
        truncated: false,
    }),
    loadData,
    save,
    confirmViaDiff: false,
    loadDetail: () => import('./TrafgenDetail'),
};
