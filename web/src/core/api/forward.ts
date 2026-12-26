import { Builder, Encoding } from 'flatbuffers';
import { Device as WireDevice, VlanRange as WireVlanRange } from '@yanet/flatbuffers/common/filterfb/v1';
import { ForwardService } from '@yanet/flatbuffers/forward';
import * as fb from '@yanet/flatbuffers/modules/forward/controlplane/forwardfb/v1';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';
import { network, readIPv4, readIPv6, vector, writeNetworks } from './filterWire';
import type { Device, VlanRange, ListConfigsResponse } from './shared';
export type { Device, VlanRange, ListConfigsResponse };

export enum ForwardMode {
    NONE = 'NONE',
    IN = 'IN',
    OUT = 'OUT',
}

export const FORWARD_MODE_LABELS: Record<ForwardMode, string> = {
    [ForwardMode.NONE]: 'NONE',
    [ForwardMode.IN]: 'IN',
    [ForwardMode.OUT]: 'OUT',
};

const FORWARD_MODE_BY_NUMBER: Record<number, ForwardMode> = {
    [fb.ForwardMode.NONE]: ForwardMode.NONE,
    [fb.ForwardMode.IN]: ForwardMode.IN,
    [fb.ForwardMode.OUT]: ForwardMode.OUT,
};

/**
 * Maps a declared mode name or number to the mode, undefined for anything
 * this build does not declare.
 */
export const declaredForwardMode = (value: ForwardMode | number | string | undefined): ForwardMode | undefined => {
    if (typeof value === 'number') {
        return FORWARD_MODE_BY_NUMBER[value];
    }
    if (typeof value !== 'string') {
        return undefined;
    }
    // An own-value check, so an inherited object key such as "toString"
    // does not pass as a declared mode.
    return (Object.values(ForwardMode) as string[]).includes(value) ? (value as ForwardMode) : undefined;
};

/** Unknown values stay in the document while the editor displays NONE. */
export const parseForwardMode = (value: ForwardMode | number | undefined): ForwardMode => {
    return declaredForwardMode(value) ?? ForwardMode.NONE;
};

export interface Action {
    target?: string;
    mode?: ForwardMode | number;
    counter?: string;
}

export interface Rule {
    action?: Action;
    devices?: Device[];
    vlan_ranges?: VlanRange[];
    sources4?: string[];
    sources6?: string[];
    destinations4?: string[];
    destinations6?: string[];
}

// Request/Response types

export interface ListConfigsRequest { }

export interface ShowConfigRequest {
    name?: string;
}

export interface ShowConfigResponse {
    name?: string;
    rules?: Rule[];
}

export interface UpdateConfigRequest {
    name?: string;
    rules?: Rule[];
}

export interface UpdateConfigResponse {}

export interface DeleteConfigRequest {
    name?: string;
}

export interface DeleteConfigResponse {}

const readRule = (rule: fb.Rule): Rule => {
    const action = rule.action();
    if (!action) throw new Error('Missing Forward action');
    return {
        action: {
            target: decodeString(action.target(Encoding.UTF8_BYTES)),
            mode: declaredForwardMode(action.mode()) ?? action.mode(),
            counter: decodeString(action.counter(Encoding.UTF8_BYTES)),
        },
        devices: Array.from({ length: rule.devicesLength() }, (_, idx) => ({
            name: decodeString(rule.devices(idx)!.name(Encoding.UTF8_BYTES)),
        })),
        vlan_ranges: Array.from({ length: rule.vlanRangesLength() }, (_, idx) => {
            const range = rule.vlanRanges(idx)!;
            return { from: range.from(), to: range.to() };
        }),
        sources4: Array.from({ length: rule.sources4Length() }, (_, idx) => readIPv4(rule.sources4(idx)!)),
        sources6: Array.from({ length: rule.sources6Length() }, (_, idx) => readIPv6(rule.sources6(idx)!)),
        destinations4: Array.from({ length: rule.destinations4Length() }, (_, idx) => readIPv4(rule.destinations4(idx)!)),
        destinations6: Array.from({ length: rule.destinations6Length() }, (_, idx) => readIPv6(rule.destinations6(idx)!)),
    };
};

const vlanEndpoint = (value = 0): number => {
    if (!Number.isInteger(value) || value < 0 || value > 4095) throw new RangeError('Invalid VLAN ' + value);
    return value;
};

const writeRule = (builder: Builder, rule: Rule) => {
    if (!rule.action) throw new Error('Missing Forward action');
    const mode = declaredForwardMode(rule.action.mode ?? ForwardMode.NONE);
    if (mode === undefined) throw new Error('Invalid Forward mode ' + rule.action.mode);
    const action = fb.Action.createAction(builder, builder.createString(rule.action.target ?? ''),
        fb.ForwardMode[mode], builder.createString(rule.action.counter ?? ''));
    const devices = fb.Rule.createDevicesVector(builder, (rule.devices ?? []).map(device =>
        WireDevice.createDevice(builder, builder.createString(device.name ?? ''))));
    const vlans = vector(builder, rule.vlan_ranges, fb.Rule.startVlanRangesVector, range =>
        WireVlanRange.createVlanRange(builder, vlanEndpoint(range.from), vlanEndpoint(range.to)));
    const ipv4 = (values: string[] = []) =>
        writeNetworks(builder, values.map(value => network(value, 32)), 32, fb.Rule.startSources4Vector);
    const ipv6 = (values: string[] = []) =>
        writeNetworks(builder, values.map(value => network(value, 128)), 128, fb.Rule.startSources6Vector);
    return fb.Rule.createRule(builder, action, devices, vlans,
        ipv4(rule.sources4), ipv6(rule.sources6), ipv4(rule.destinations4), ipv6(rule.destinations6));
};

export const forward = {
    listConfigs: async (options?: CallOptions): Promise<ListConfigsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListConfigsRequest.createListConfigsRequest(builder));
        const response = await call(ForwardService.ListConfigs, builder.asUint8Array(), options);
        return {
            configs: Array.from({ length: response.configsLength() }, (_, idx) =>
                decodeString(response.configs(idx, Encoding.UTF8_BYTES))),
        };
    },

    showConfig: async (request: ShowConfigRequest, options?: CallOptions): Promise<ShowConfigResponse> => {
        const builder = new Builder();
        builder.finish(fb.ShowConfigRequest.createShowConfigRequest(builder, builder.createString(request.name ?? '')));
        const response = await call(ForwardService.ShowConfig, builder.asUint8Array(), options);
        return {
            name: decodeString(response.name(Encoding.UTF8_BYTES)),
            rules: Array.from({ length: response.rulesLength() }, (_, idx) => readRule(response.rules(idx)!)),
        };
    },

    updateConfig: async (request: UpdateConfigRequest, options?: CallOptions): Promise<UpdateConfigResponse> => {
        const builder = new Builder();
        const rules = (request.rules ?? []).map(rule => writeRule(builder, rule));
        builder.finish(fb.UpdateConfigRequest.createUpdateConfigRequest(builder,
            builder.createString(request.name ?? ''), fb.UpdateConfigRequest.createRulesVector(builder, rules)));
        await call(ForwardService.UpdateConfig, builder.asUint8Array(), options);
        return {};
    },

    deleteConfig: async (request: DeleteConfigRequest, options?: CallOptions): Promise<DeleteConfigResponse> => {
        const builder = new Builder();
        builder.finish(fb.DeleteConfigRequest.createDeleteConfigRequest(builder, builder.createString(request.name ?? '')));
        await call(ForwardService.DeleteConfig, builder.asUint8Array(), options);
        return {};
    },
};
