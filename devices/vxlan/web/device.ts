import './vxlan.scss';
import { ApiError, devices } from '@yanet/core/api';
import type { BaseDevice, DeviceTypeManifest } from '@yanet/core/registry';
import { vxlanExt, isValidExt, resolvedExt, DEFAULT_DST_PORT } from './types';
import { IconVxlan } from './icon';

// Commands can submit edits independently of the Save button.
const save = async (device: BaseDevice): Promise<Record<string, unknown>> => {
    if (!isValidExt(vxlanExt(device))) {
        throw new Error('tunnel settings are incomplete or invalid');
    }
    const ext = resolvedExt(device);
    await devices.updateVxlan({
        name: device.id.name ?? '',
        device: { input: device.inputPipelines, output: device.outputPipelines },
        ...ext,
    });
    return { ...ext };
};

// The control plane forgets tunnel settings on restart. Only a 404
// allows the operator to enter them again from an empty form.
const loadData = async (device: BaseDevice): Promise<Record<string, unknown>> => {
    try {
        const response = await devices.getVxlan(device.id.name ?? '');
        return {
            vni: response.vni(),
            dstPort: response.dstPort(),
            srcMac: response.srcMac() ?? '',
            dstMac: response.dstMac() ?? '',
            srcIp: response.srcIp() ?? '',
            dstIp: response.dstIp() ?? '',
        };
    } catch (error) {
        if (error instanceof ApiError && error.status === 404) {
            return {};
        }
        throw error;
    }
};

export const deviceType: DeviceTypeManifest = {
    type: 'vxlan',
    label: 'VXLAN',
    pluralLabel: 'VXLAN',
    navOrder: 40,
    icon: IconVxlan,
    accentColor: 'var(--blue)',
    kindTag: (device) => {
        const { vni } = vxlanExt(device);
        return `VXLAN · ${vni ?? '—'}`;
    },
    typeDescription: 'tunnel (vxlan)',
    rowSubtitle: () => 'vxlan · —',
    rowBadge: (device) => {
        const { vni } = vxlanExt(device);
        return vni !== undefined ? String(vni) : undefined;
    },
    parentGroupLabel: '∅ orphan VXLANs',
    propertyRows: (device) => {
        const { vni, dstPort, srcMac, dstMac, srcIp, dstIp } = vxlanExt(device);
        return [
            { label: 'VNI', value: vni !== undefined ? String(vni) : '—', mono: true },
            { label: 'Dst port', value: dstPort !== undefined ? String(dstPort) : '—', mono: true },
            { label: 'Src MAC', value: srcMac || '—', mono: true },
            { label: 'Dst MAC', value: dstMac || '—', mono: true },
            { label: 'Src IP', value: srcIp || '—', mono: true },
            { label: 'Dst IP', value: dstIp || '—', mono: true },
        ];
    },
    createDefaults: () => ({
        vni: 0,
        dstPort: DEFAULT_DST_PORT,
        srcMac: '',
        dstMac: '',
        srcIp: '',
        dstIp: '',
    }),
    loadData,
    extValid: (device) => isValidExt(vxlanExt(device)),
    extDirty: (device, snapshot) => {
        const current = vxlanExt(device);
        const clean = snapshot ? vxlanExt(snapshot) : undefined;
        return device.isNew || (clean != null && (
            current.vni !== clean.vni
            || current.dstPort !== clean.dstPort
            || current.srcMac !== clean.srcMac
            || current.dstMac !== clean.dstMac
            || current.srcIp !== clean.srcIp
            || current.dstIp !== clean.dstIp
        ));
    },
    diffYaml: (device) => {
        const ext = resolvedExt(device);
        return {
            vni: ext.vni,
            dst_port: ext.dstPort,
            src_mac: ext.srcMac,
            dst_mac: ext.dstMac,
            src_ip: ext.srcIp,
            dst_ip: ext.dstIp,
        };
    },
    loadDetail: () => import('./VxlanDetail'),
    save,
};
