import { createService, type CallOptions } from './client';

// Types matching aclpb/acl.proto and filterpb/filter.proto exactly.
// No Action.counter, no keep_state, no MapConfig, no DUMP kind.

import type { VlanRange, Device, ListConfigsResponse } from './shared';
export type { VlanRange, Device, ListConfigsResponse };

export interface PortRange {
    from?: number;
    to?: number;
}

export interface ProtoRange {
    from?: number;
    to?: number;
}

export enum ActionKind {
    ACTION_KIND_PASS = 0,
    ACTION_KIND_DENY = 1,
    ACTION_KIND_COUNT = 2,
    ACTION_KIND_CHECK_STATE = 4,
    ACTION_KIND_CREATE_STATE = 5,
    ACTION_KIND_LOG = 6,
}

/** Human-readable label for each ActionKind. */
export const ACTION_KIND_LABELS: Record<ActionKind, string> = {
    [ActionKind.ACTION_KIND_PASS]: 'pass',
    [ActionKind.ACTION_KIND_DENY]: 'deny',
    [ActionKind.ACTION_KIND_COUNT]: 'count',
    [ActionKind.ACTION_KIND_CHECK_STATE]: '?state',
    [ActionKind.ACTION_KIND_CREATE_STATE]: '+state',
    [ActionKind.ACTION_KIND_LOG]: 'log',
};

export interface Action {
    kind?: ActionKind;
}

/**
 * Fragment condition of a rule. The kind travels as the proto enum,
 * a number or its declared name depending on the gateway encoding.
 */
export interface Fragment {
    kind?: number | string;
}

/** Reports whether the fragment condition matches non-initial fragments. */
export const isFragmentFrag = (fragment?: Fragment): boolean =>
    fragment?.kind === 2 || fragment?.kind === 'FRAGMENT_KIND_FRAG';

/** Declared rule kind: the network layers a rule speaks about. */
export type RuleKind =
    | 'RULE_KIND_UNSPECIFIED'
    | 'RULE_KIND_L2'
    | 'RULE_KIND_L3'
    | 'RULE_KIND_L4';

/** The kinds whose absent conditions are the wildcards the service expands. */
export const ABSENT_ANY_KINDS: ReadonlySet<RuleKind> = new Set(['RULE_KIND_L3', 'RULE_KIND_L4']);

export interface Rule {
    kind?: RuleKind;
    fragment?: Fragment;
    actions?: Action[];
    counter?: string;
    devices?: Device[];
    vlan_ranges?: VlanRange[];
    // Family-typed network lists (commonpb.IPv4Network and
    // commonpb.IPv6Network), serialized by the gateway as bare network
    // strings.
    sources4?: string[];
    sources6?: string[];
    destinations4?: string[];
    destinations6?: string[];
    proto_ranges?: ProtoRange[];
    src_port_ranges?: PortRange[];
    dst_port_ranges?: PortRange[];
}

export interface ShowConfigRequest {
    name?: string;
}

export interface ShowConfigResponse {
    name?: string;
    rules?: Rule[];
    fwtable_name_v4?: string;
    fwtable_name_v6?: string;
}

export interface UpdateConfigRequest {
    name?: string;
    rules?: Rule[];
    fwtable_name_v4?: string;
    fwtable_name_v6?: string;
}

export interface UpdateConfigResponse {}

export interface DeleteConfigRequest {
    name?: string;
}

export interface DeleteConfigResponse {}

const aclService = createService('modules.acl.controlplane.aclpb.v1.ACLService');

export const acl = {
    listConfigs: (options?: CallOptions): Promise<ListConfigsResponse> =>
        aclService.call<ListConfigsResponse>('ListConfigs', options),

    showConfig: (request: ShowConfigRequest, options?: CallOptions): Promise<ShowConfigResponse> =>
        aclService.callWithBody<ShowConfigResponse>('ShowConfig', request, options),

    updateConfig: (request: UpdateConfigRequest, options?: CallOptions): Promise<UpdateConfigResponse> =>
        aclService.callWithBody<UpdateConfigResponse>('UpdateConfig', request, {
            compress: true,
            ...options,
        }),

    deleteConfig: (request: DeleteConfigRequest, options?: CallOptions): Promise<DeleteConfigResponse> =>
        aclService.callWithBody<DeleteConfigResponse>('DeleteConfig', request, options),
};
