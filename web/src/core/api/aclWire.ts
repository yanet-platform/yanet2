import { Builder, Encoding, type Offset } from 'flatbuffers';
import { Device, Fragment, PortRange, ProtoRange } from '@yanet/flatbuffers/common/filterfb/v1';
import * as fb from '@yanet/flatbuffers/modules/acl/controlplane/aclfb/v1';
import type { Action, Rule, Transport, UpdateConfigRequest } from './acl';
import { decodeString } from './fb';
import { network, readIPv4, readIPv6, vector, writeNetworks } from './filterWire';

export const TCP_FLAGS = ['fin', 'syn', 'rst', 'psh', 'ack', 'urg', 'ece', 'cwr'] as const;

// Share only complete, ordered vectors within one message. Fixed-width
// address and mask pairs keep duplicates and both halves of an IPv6 mask.
const networkWriter = (builder: Builder, width: 32 | 128) => {
    const vectors = new Map<string, Offset>();
    return (values?: string[]) => {
        if (!values?.length) return 0;
        const networks = values.map(value => network(value, width));
        const key = networks.map(({ address, mask }) => address + '/' + mask).join(',');
        const found = vectors.get(key);
        if (found !== undefined) return found;
        const start = width === 32 ? fb.Rule.startSources4Vector : fb.Rule.startSources6Vector;
        const offset = writeNetworks(builder, networks, width, start);
        vectors.set(key, offset);
        return offset;
    };
};

// FlatBuffers writes integers modulo the field width. Reject values that
// would silently change a rule before the server can check it.
const uint32 = (value = 0): number => {
    if (!Number.isInteger(value) || value < 0 || value > 0xffffffff) {
        throw new Error('Invalid ACL integer: ' + value);
    }
    return value;
};

const writeTransport = (builder: Builder, condition: Transport) => {
    if ('tcp' in condition) {
        const flags = condition.tcp;
        const header = fb.Tcp.createTcp(builder,
            flags.fin ?? null, flags.syn ?? null, flags.rst ?? null, flags.psh ?? null,
            flags.ack ?? null, flags.urg ?? null, flags.ece ?? null, flags.cwr ?? null);
        return fb.Transport.createTransport(builder, fb.Protocol.Tcp, header);
    }
    if ('udp' in condition) {
        return fb.Transport.createTransport(builder, fb.Protocol.Udp, fb.Udp.createUdp(builder));
    }
    const v6 = 'icmpv6' in condition;
    const { types } = v6 ? condition.icmpv6 : condition.icmp;
    const list = types ? fb.IcmpTypes.createIcmpTypes(builder, fb.IcmpTypes.createValuesVector(builder, (types.values ?? []).map(uint32))) : 0;
    return fb.Transport.createTransport(builder, v6 ? fb.Protocol.Icmpv6 : fb.Protocol.Icmp, fb.Icmp.createIcmp(builder, list));
};

export const encodeUpdate = (request: UpdateConfigRequest): Uint8Array => {
    const builder = new Builder();
    const networks4 = networkWriter(builder, 32);
    const networks6 = networkWriter(builder, 128);
    const offsets = (request.rules ?? []).map(rule => {
        const actions = vector(builder, rule.actions, fb.Rule.startActionsVector,
            action => fb.Action.createAction(builder, uint32(action.kind)));
        const counter = builder.createString(rule.counter ?? '');
        const devices = fb.Rule.createDevicesVector(builder, (rule.devices ?? []).map(device =>
            Device.createDevice(builder, builder.createString(device.name ?? ''))));
        const sources4 = networks4(rule.sources4);
        const sources6 = networks6(rule.sources6);
        const destinations4 = networks4(rule.destinations4);
        const destinations6 = networks6(rule.destinations6);
        const protocols = vector(builder, rule.proto_ranges, fb.Rule.startProtoRangesVector,
            span => ProtoRange.createProtoRange(builder, uint32(span.from), uint32(span.to)));
        const transports = fb.Rule.createTransportsVector(builder,
            (rule.transports ?? []).map(condition => writeTransport(builder, condition)));
        const source = vector(builder, rule.src_port_ranges, fb.Rule.startSrcPortRangesVector,
            span => PortRange.createPortRange(builder, uint32(span.from), uint32(span.to)));
        const destination = vector(builder, rule.dst_port_ranges, fb.Rule.startDstPortRangesVector,
            span => PortRange.createPortRange(builder, uint32(span.from), uint32(span.to)));

        fb.Rule.startRule(builder);
        fb.Rule.addKind(builder, uint32(rule.kind));
        if (rule.fragment) {
            fb.Rule.addFragment(builder, Fragment.createFragment(builder, uint32(rule.fragment.kind)));
        }
        fb.Rule.addDstPortRanges(builder, destination);
        fb.Rule.addSrcPortRanges(builder, source);
        fb.Rule.addTransports(builder, transports);
        fb.Rule.addProtoRanges(builder, protocols);
        fb.Rule.addDestinations6(builder, destinations6);
        fb.Rule.addDestinations4(builder, destinations4);
        fb.Rule.addSources6(builder, sources6);
        fb.Rule.addSources4(builder, sources4);
        fb.Rule.addDevices(builder, devices);
        fb.Rule.addCounter(builder, counter);
        fb.Rule.addActions(builder, actions);
        return fb.Rule.endRule(builder);
    });
    builder.finish(fb.UpdateConfigRequest.createUpdateConfigRequest(builder,
        builder.createString(request.name ?? ''), fb.UpdateConfigRequest.createRulesVector(builder, offsets),
        builder.createString(request.fwtable_name_v4 ?? ''), builder.createString(request.fwtable_name_v6 ?? '')));
    return builder.asUint8Array();
};

const readTransport = (value: fb.Transport): Transport => {
    const protocol = value.protocolType();
    switch (protocol) {
        case fb.Protocol.Tcp: {
            const header: fb.Tcp = value.protocol(new fb.Tcp());
            const tcp: Extract<Transport, { tcp: unknown }>['tcp'] = {};
            for (const flag of TCP_FLAGS) {
                const state = header[flag]();
                if (state !== null) tcp[flag] = state;
            }
            return { tcp };
        }
        case fb.Protocol.Udp: return { udp: {} };
        case fb.Protocol.Icmp:
        case fb.Protocol.Icmpv6: {
            const header: fb.Icmp = value.protocol(new fb.Icmp());
            const types = header.types();
            const condition = types ? { types: { values: Array.from(types.valuesArray() ?? []) } } : {};
            return protocol === fb.Protocol.Icmp ? { icmp: condition } : { icmpv6: condition };
        }
        default: throw new Error('Unknown ACL transport');
    }
};

const range = (span: PortRange | ProtoRange) => ({ from: span.from(), to: span.to() });

export const readRule = (rule: fb.Rule): Rule => {
    const fragment = rule.fragment();
    return {
        kind: Number(rule.kind()),
        fragment: fragment ? { kind: fragment.kind() } : undefined,
        counter: decodeString(rule.counter(Encoding.UTF8_BYTES)),
        actions: Array.from({ length: rule.actionsLength() }, (_, idx): Action => ({ kind: Number(rule.actions(idx)!.kind()) })),
        devices: Array.from({ length: rule.devicesLength() }, (_, idx) => ({
            name: decodeString(rule.devices(idx)!.name(Encoding.UTF8_BYTES)),
        })),
        sources4: Array.from({ length: rule.sources4Length() }, (_, idx) => readIPv4(rule.sources4(idx)!)),
        sources6: Array.from({ length: rule.sources6Length() }, (_, idx) => readIPv6(rule.sources6(idx)!)),
        destinations4: Array.from({ length: rule.destinations4Length() }, (_, idx) => readIPv4(rule.destinations4(idx)!)),
        destinations6: Array.from({ length: rule.destinations6Length() }, (_, idx) => readIPv6(rule.destinations6(idx)!)),
        proto_ranges: Array.from({ length: rule.protoRangesLength() }, (_, idx) => range(rule.protoRanges(idx)!)),
        transports: Array.from({ length: rule.transportsLength() }, (_, idx) => readTransport(rule.transports(idx)!)),
        src_port_ranges: Array.from({ length: rule.srcPortRangesLength() }, (_, idx) => range(rule.srcPortRanges(idx)!)),
        dst_port_ranges: Array.from({ length: rule.dstPortRangesLength() }, (_, idx) => range(rule.dstPortRanges(idx)!)),
    };
};
