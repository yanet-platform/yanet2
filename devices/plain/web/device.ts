import { devices } from '@yanet/core/api';
import type { BaseDevice, DeviceTypeManifest } from '@yanet/core/registry';
import { IconPlain } from './icon';

const save = async (device: BaseDevice): Promise<Record<string, unknown>> => {
    await devices.updatePlain({
        name: device.id.name,
        device: { input: device.inputPipelines, output: device.outputPipelines },
    });
    return {};
};

export const deviceType: DeviceTypeManifest = {
    type: 'plain',
    label: 'Plain',
    pluralLabel: 'Plain',
    navOrder: 10,
    icon: IconPlain,
    accentColor: 'var(--teal)',
    kindTag: device => device.logical ? 'LOGICAL' : 'PHYSICAL',
    typeDescription: 'plain',
    rowSubtitle: () => '— · —',
    parentMode: 'instances',
    propertyRows: device => device.logical ? [] : [
        { label: 'Driver', value: '—', mono: true },
        { label: 'PCI bus', value: '—', mono: true },
    ],
    save,
};
