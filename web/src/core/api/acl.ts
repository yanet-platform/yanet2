import { Builder, Encoding } from 'flatbuffers';
import { ACLService } from '@yanet/flatbuffers/acl';
import * as fb from '@yanet/flatbuffers/modules/acl/controlplane/aclfb/v1';
import { encodeUpdate, readRule, TCP_FLAGS } from './aclWire';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';
import type { Device, ListConfigsResponse } from './shared';
export type { Device, ListConfigsResponse };

export interface PortRange {
    from?: number;
    to?: number;
}

export interface ProtoRange {
    from?: number;
    to?: number;
}

export enum ActionKind {
    ACTION_KIND_PASS = fb.ActionKind.Pass,
    ACTION_KIND_DENY = fb.ActionKind.Deny,
    ACTION_KIND_COUNT = fb.ActionKind.Count,
    ACTION_KIND_CHECK_STATE = fb.ActionKind.CheckState,
    ACTION_KIND_CREATE_STATE = fb.ActionKind.CreateState,
    ACTION_KIND_LOG = fb.ActionKind.Log,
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

export interface Fragment {
    kind?: number;
}

export enum FragmentKind {
    FRAGMENT_KIND_ANY = 0,
    FRAGMENT_KIND_NONE = 1,
    FRAGMENT_KIND_FRAG = 2,
}

/** Reports whether the fragment condition matches non-initial fragments. */
export const isFragmentFrag = (fragment?: Fragment): boolean =>
    fragment?.kind === FragmentKind.FRAGMENT_KIND_FRAG;

export enum RuleKind {
    RULE_KIND_UNSPECIFIED = fb.RuleKind.Unspecified,
    RULE_KIND_L2 = fb.RuleKind.L2,
    RULE_KIND_L3 = fb.RuleKind.L3,
    RULE_KIND_L4 = fb.RuleKind.L4,
}

/** Maps a declared rule kind name to its number, undefined when unknown. */
export const RULE_KIND_FROM_NAME: Readonly<Record<string, RuleKind>> = {
    RULE_KIND_UNSPECIFIED: RuleKind.RULE_KIND_UNSPECIFIED,
    RULE_KIND_L2: RuleKind.RULE_KIND_L2,
    RULE_KIND_L3: RuleKind.RULE_KIND_L3,
    RULE_KIND_L4: RuleKind.RULE_KIND_L4,
};

/** Maps a rule kind number to its declared name. */
export const RULE_KIND_NAMES: Readonly<Record<number, string>> = {
    [RuleKind.RULE_KIND_UNSPECIFIED]: 'RULE_KIND_UNSPECIFIED',
    [RuleKind.RULE_KIND_L2]: 'RULE_KIND_L2',
    [RuleKind.RULE_KIND_L3]: 'RULE_KIND_L3',
    [RuleKind.RULE_KIND_L4]: 'RULE_KIND_L4',
};

/** Maps a fragment kind name to its number, undefined when unknown. */
export const FRAGMENT_KIND_FROM_NAME: Readonly<Record<string, number>> = {
    FRAGMENT_KIND_ANY: FragmentKind.FRAGMENT_KIND_ANY,
    FRAGMENT_KIND_NONE: FragmentKind.FRAGMENT_KIND_NONE,
    FRAGMENT_KIND_FRAG: FragmentKind.FRAGMENT_KIND_FRAG,
};

export { TCP_FLAGS };
type Icmp = { types?: { values?: number[] } };
export type Transport =
    | { tcp: Partial<Record<typeof TCP_FLAGS[number], boolean>> }
    | { udp: Record<string, never> }
    | { icmp: Icmp }
    | { icmpv6: Icmp };

export interface Rule {
    kind?: RuleKind;
    fragment?: Fragment;
    actions?: Action[];
    counter?: string;
    devices?: Device[];
    sources4?: string[];
    sources6?: string[];
    destinations4?: string[];
    destinations6?: string[];
    transports?: Transport[];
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

export const acl = {
    listConfigs: async (options?: CallOptions): Promise<ListConfigsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListConfigsRequest.createListConfigsRequest(builder));
        const response = await call(ACLService.ListConfigs, builder.asUint8Array(), options);
        return {
            configs: Array.from({ length: response.configsLength() }, (_, idx) =>
                decodeString(response.configs(idx, Encoding.UTF8_BYTES))),
        };
    },

    showConfig: async (request: ShowConfigRequest, options?: CallOptions): Promise<ShowConfigResponse> => {
        const builder = new Builder();
        builder.finish(fb.ShowConfigRequest.createShowConfigRequest(builder, builder.createString(request.name ?? '')));
        const response = await call(ACLService.ShowConfig, builder.asUint8Array(), options);
        return {
            name: decodeString(response.name(Encoding.UTF8_BYTES)),
            fwtable_name_v4: decodeString(response.fwtableNameV4(Encoding.UTF8_BYTES)),
            fwtable_name_v6: decodeString(response.fwtableNameV6(Encoding.UTF8_BYTES)),
            rules: Array.from({ length: response.rulesLength() }, (_, idx) => readRule(response.rules(idx)!)),
        };
    },

    updateConfig: async (request: UpdateConfigRequest, options?: CallOptions): Promise<UpdateConfigResponse> => {
        await call(ACLService.UpdateConfig, encodeUpdate(request), { compress: true, ...options });
        return {};
    },

    deleteConfig: async (request: DeleteConfigRequest, options?: CallOptions): Promise<DeleteConfigResponse> => {
        const builder = new Builder();
        builder.finish(fb.DeleteConfigRequest.createDeleteConfigRequest(builder, builder.createString(request.name ?? '')));
        await call(ACLService.DeleteConfig, builder.asUint8Array(), options);
        return {};
    },
};
