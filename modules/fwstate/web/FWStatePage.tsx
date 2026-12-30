import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Encoding } from 'flatbuffers';
import { useVirtualizer } from '@tanstack/react-virtual';
import {
    Button,
    Icon,
    Label,
    SegmentedRadioGroup,
    Select,
    Switch,
    Text,
    TextInput,
    Tooltip,
} from '@gravity-ui/uikit';
import { CircleInfo, Plus } from '@gravity-ui/icons';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { useConfigListCache, useSearchParamHelpers, usePageContribution, useContainerHeight, useTabCycle, useUnsavedChangesBlocker } from '@yanet/core/hooks';
import { API, inventoryConfigNames, loadKnownConfigs, unionConfigNames } from '@yanet/core/api';
import { decodeString } from '@yanet/core/api/fb';
import { SyncMode } from '@yanet/flatbuffers/modules/fwstate/controlplane/fwstatefb/v1';
import { formatSyncAddress } from '@yanet/core/api/fwstate';
import {
    Direction, formatStateAddress, MapKind, type FwStateEntry, type ListEntriesRequest, type MapStats,
} from '@yanet/core/api/fwstatemap';
import { ConfigTabStrip, PageLayout, PageLoader, EmptyPagePlaceholder } from '@yanet/core/components';
import { isValidIPAddress, parseIPToBytes } from '@yanet/core/utils/netip';
import { formatBytes, toaster, compareNatural, warnConfigsUnknown } from '@yanet/core/utils';
import { AddConfigModal, CommandPaletteHeader, ConfirmModal, DeleteConfigModal } from '@yanet/core/components';
import { SaveIcon, TrashIcon } from '@yanet/core/components/draft';
import type { Command, PagePaletteContribution } from '@yanet/core/components/command-palette';
import '@yanet/core/styles/chrome.scss';
import './fwstate.scss';

// One sync endpoint form entry: an all-empty entry is left unconfigured.
interface DraftSyncEndpoint {
    mode: 'PIPELINE' | 'IN' | 'OUT';
    device: string;
    src: string;
    dst: string;
    port: string;
}

const emptyDraftSyncEndpoint = (): DraftSyncEndpoint => ({ src: '', dst: '', port: '', mode: 'PIPELINE', device: '' });

// One sync listener form entry: an all-empty entry is left unconfigured.
interface DraftSyncListener {
    dst: string;
    port: string;
}

const emptyDraftSyncListener = (): DraftSyncListener => ({ dst: '', port: '' });

interface DraftConfig {
    mapNameV4: string;
    mapNameV6: string;
    endpoints: DraftSyncEndpoint[];
    listeners: DraftSyncListener[];
    tcpSynAck: string;
    tcpSyn: string;
    tcpFin: string;
    tcp: string;
    udp: string;
    defaultTimeout: string;
    // Raw Sync MTU input; empty leaves the stored value unchanged.
    syncMtu: string;
    isLocalOnly: boolean;
}

const DEFAULT_NS = {
    tcpSynAck: 120_000_000_000n,
    tcpSyn: 120_000_000_000n,
    tcpFin: 120_000_000_000n,
    tcp: 120_000_000_000n,
    udp: 30_000_000_000n,
    defaultTimeout: 16_000_000_000n,
};

const STATES_TABLE_ROW_HEIGHT = 38;
const STATES_TABLE_OVERSCAN = 12;
const STATES_TABLE_LOAD_THRESHOLD = 60;
const STATES_TABLE_MAX_BATCH_SIZE = 10000;
const STATES_CURSORBAR_HEIGHT = 41;

const formatDurationNsAsSeconds = (value: bigint): string => {
    const seconds = value / 1_000_000_000n;
    const remainder = value % 1_000_000_000n;
    if (remainder === 0n) return String(seconds);
    return seconds + '.' + String(remainder).padStart(9, '0').replace(/0+$/, '');
};

const parseDurationToNs = (value: string): bigint | null => {
    const match = value.trim().toLowerCase().match(/^(\d+(?:\.\d+)?)(ns|ms|s|m|h)?$/);
    if (!match) return null;
    const units: Record<string, number> = { ns: 1, ms: 1e6, s: 1e9, m: 60e9, h: 3600e9 };
    const ns = Math.round(Number(match[1]) * units[match[2] ?? 's']);
    return Number.isSafeInteger(ns) ? BigInt(ns) : null;
};

const isValidIPv6Address = (value: string): boolean => {
    return isValidIPAddress(value) && value.includes(':');
};

const isZeroIPv6Address = (value: string): boolean => {
    const bytes = parseIPToBytes(value);
    return Boolean(bytes && bytes.length === 16 && bytes.every((byte) => byte === 0));
};

const isValidNonzeroIPv6Address = (value: string): boolean => {
    return isValidIPv6Address(value) && !isZeroIPv6Address(value);
};

const isIPv4MappedIPv6Address = (value: string): boolean => {
    const bytes = parseIPToBytes(value);
    return Boolean(
        bytes &&
        bytes.length === 16 &&
        bytes.slice(0, 10).every((byte) => byte === 0) &&
        bytes[10] === 0xff &&
        bytes[11] === 0xff,
    );
};

// The service rejects IPv4-mapped addresses for every sync destination,
// so the form fails the field instead of letting the save hit the API
// refusal.
const isValidSyncAddress = (value: string): boolean => {
    return isValidNonzeroIPv6Address(value) && !isIPv4MappedIPv6Address(value);
};

// An endpoint source additionally names the router itself, never a
// multicast group (RFC 4291).
const isValidEndpointSourceAddress = (value: string): boolean => {
    if (!isValidSyncAddress(value)) return false;
    const bytes = parseIPToBytes(value);
    return Boolean(bytes && bytes[0] !== 0xff);
};

// An endpoint entry is configured when any of its fields is filled in; a
// configured entry must then be complete to save.
const isDraftEndpointConfigured = (endpoint: DraftSyncEndpoint): boolean => {
    return endpoint.mode !== 'PIPELINE' || endpoint.src.trim() !== '' || endpoint.dst.trim() !== '' || endpoint.port.trim() !== '';
};

// A listener entry is configured when any of its fields is filled in.
const isDraftListenerConfigured = (listener: DraftSyncListener): boolean => {
    return listener.dst.trim() !== '' || listener.port.trim() !== '';
};

// Parse an endpoint port input: null for anything but a decimal integer in
// 1..65535.
const parseEndpointPort = (value: string): number | null => {
    const trimmed = value.trim();
    if (!/^\d+$/.test(trimmed)) return null;
    const parsed = Number(trimmed);
    if (!Number.isInteger(parsed) || parsed < 1 || parsed > 65535) return null;
    return parsed;
};

// Parse the Sync MTU input: undefined for an empty input, which leaves the
// stored value unchanged, null for anything but a plain decimal 16-bit
// integer. The service checks the accepted range.
const parseSyncMtuInput = (value: string): number | undefined | null => {
    const trimmed = value.trim();
    if (trimmed === '') return undefined;
    if (!/^\d+$/.test(trimmed)) return null;
    const parsed = Number(trimmed);
    return parsed <= 65535 ? parsed : null;
};

const isValidSyncMtuInput = (value: string): boolean => parseSyncMtuInput(value) !== null;

// An empty string keeps the field unset (the server default applies);
// anything else must be a plain decimal byte count. The service checks the
// accepted range.
const isValidStashSizeInput = (value: string): boolean => {
    const trimmed = value.trim();
    if (trimmed === '') return true;
    return /^\d+$/.test(trimmed) && Number.isSafeInteger(Number(trimmed));
};

const parseStashSizeInput = (value: string): bigint | undefined => {
    const trimmed = value.trim();
    if (trimmed === '' || !isValidStashSizeInput(trimmed)) return undefined;
    return BigInt(trimmed);
};

const toDraftConfig = (config: Awaited<ReturnType<typeof API.fwstate.showConfig>> | null, isLocalOnly: boolean): DraftConfig => {
    const sync = config?.syncConfig();
    return {
        mapNameV4: decodeString(config?.mapNameV4(Encoding.UTF8_BYTES)),
        mapNameV6: decodeString(config?.mapNameV6(Encoding.UTF8_BYTES)),
        endpoints: sync ? Array.from({ length: sync.endpointsLength() }, (_, idx) => {
            const endpoint = sync.endpoints(idx)!;
            const target = idx < sync.endpointTargetsLength() ? sync.endpointTargets(idx) : null;
            return {
                mode: target?.mode() === SyncMode.IN ? 'IN' : target?.mode() === SyncMode.OUT ? 'OUT' : 'PIPELINE',
                device: decodeString(target?.device(Encoding.UTF8_BYTES)),
                src: formatSyncAddress(endpoint.srcAddr()!),
                dst: formatSyncAddress(endpoint.dstAddr()!),
                port: String(endpoint.port()),
            };
        }) : [],
        listeners: sync ? Array.from({ length: sync.listenersLength() }, (_, idx) => {
            const listener = sync.listeners(idx)!;
            return { dst: formatSyncAddress(listener.dstAddr()!), port: String(listener.port()) };
        }) : [],
        tcpSynAck: formatDurationNsAsSeconds(sync?.tcpSynAck() ?? DEFAULT_NS.tcpSynAck),
        tcpSyn: formatDurationNsAsSeconds(sync?.tcpSyn() ?? DEFAULT_NS.tcpSyn),
        tcpFin: formatDurationNsAsSeconds(sync?.tcpFin() ?? DEFAULT_NS.tcpFin),
        tcp: formatDurationNsAsSeconds(sync?.tcp() ?? DEFAULT_NS.tcp),
        udp: formatDurationNsAsSeconds(sync?.udp() ?? DEFAULT_NS.udp),
        defaultTimeout: formatDurationNsAsSeconds(sync?.default_() ?? DEFAULT_NS.defaultTimeout),
        syncMtu: String(sync?.syncMtu() ?? 1500),
        isLocalOnly,
    };
};

const parseLayerIndex = (value: string | null): number => {
    const trimmed = value?.trim();
    if (!trimmed || !/^\d+$/.test(trimmed)) return 0;
    const parsed = Number(trimmed);
    return Number.isFinite(parsed) ? Math.min(parsed, Number.MAX_SAFE_INTEGER) : 0;
};

const fmtInt = (n: number): string => n.toLocaleString('en-US');

const fmtCompact = (value: bigint): string => {
    const n = Number(value);
    if (n >= 1e6) return (n / 1e6).toFixed(n >= 1e7 ? 1 : 2) + 'M';
    if (n >= 1e3) return (n / 1e3).toFixed(n >= 1e4 ? 1 : 2) + 'k';
    return String(n);
};

const formatNsUtc = (value?: bigint): string => {
    if (!value) return '-';
    return new Date(Number(value / 1_000_000n)).toISOString();
};

const formatMemoryBytes = (value?: bigint): string => value === undefined ? '-' : formatBytes(value);

const FLAG_TONES: Array<{ bit: number; label: string }> = [
    { bit: 0x01, label: 'FIN' },
    { bit: 0x02, label: 'SYN' },
    { bit: 0x04, label: 'RST' },
    { bit: 0x08, label: 'ACK' },
];

const QP_TAB = 'tab';
const QP_CONFIG = 'config';
const QP_FAMILY = 'family';
const QP_DIRECTION = 'direction';
const QP_LAYER = 'layer';
const QP_EXPIRED = 'expired';

interface StatesQuery {
    isIpv6: boolean;
    layerIndex: number;
    direction: Direction;
    includeExpired: boolean;
}

const getStatesQuery = (params: URLSearchParams): StatesQuery => {
    const familyValue = params.get(QP_FAMILY);
    const directionValue = params.get(QP_DIRECTION);
    const layerValue = params.get(QP_LAYER);
    const expiredValue = params.get(QP_EXPIRED);

    const isIpv6 = familyValue === 'ipv4' ? false : true;
    const direction = directionValue === 'backward' ? Direction.BACKWARD : Direction.FORWARD;
    const layerIndex = parseLayerIndex(layerValue);
    const includeExpired = expiredValue === '1';

    return {
        isIpv6,
        layerIndex,
        direction,
        includeExpired,
    };
};

const getStatesQueryParamValues = (query: StatesQuery): Record<string, string | null> => {
    return {
        [QP_FAMILY]: query.isIpv6 ? 'ipv6' : 'ipv4',
        [QP_DIRECTION]: query.direction === Direction.BACKWARD ? 'backward' : null,
        [QP_LAYER]: query.layerIndex > 0 ? String(query.layerIndex) : null,
        [QP_EXPIRED]: query.includeExpired ? '1' : null,
    };
};

const getStatesQueryParamUpdates = (params: URLSearchParams, query: StatesQuery): Record<string, string | null> => {
    const normalized = getStatesQueryParamValues(query);
    const updates: Record<string, string | null> = {};

    if (params.get(QP_FAMILY) !== normalized[QP_FAMILY]) {
        updates[QP_FAMILY] = normalized[QP_FAMILY];
    }
    if (params.get(QP_DIRECTION) !== normalized[QP_DIRECTION]) {
        updates[QP_DIRECTION] = normalized[QP_DIRECTION];
    }
    if (params.get(QP_LAYER) !== normalized[QP_LAYER]) {
        updates[QP_LAYER] = normalized[QP_LAYER];
    }
    if (params.get(QP_EXPIRED) !== normalized[QP_EXPIRED]) {
        updates[QP_EXPIRED] = normalized[QP_EXPIRED];
    }

    return updates;
};

type StateSubTab = 'configuration' | 'states' | 'statistics';

const STATE_SUB_TABS: Array<{ id: StateSubTab; label: string }> = [
    { id: 'configuration', label: 'Configuration' },
    { id: 'states', label: 'States' },
    { id: 'statistics', label: 'Statistics' },
];

const isStateSubTab = (value: string | null): value is StateSubTab => {
    return STATE_SUB_TABS.some((tab) => tab.id === value);
};

const getStateSubTab = (params: URLSearchParams): StateSubTab => {
    const value = params.get(QP_TAB);
    return isStateSubTab(value) ? value : 'states';
};

const decodeFlags = (rawFlags: number | string | null | undefined): { source: string[]; destination: string[] } => {
    const value = typeof rawFlags === 'number' ? rawFlags : Number(rawFlags);
    if (!Number.isInteger(value) || value < 0) {
        return { source: [], destination: [] };
    }
    const sourceFlagsValue = value & 0x0f;
    const destinationFlagsValue = (value >> 4) & 0x0f;
    const sourceFlags = FLAG_TONES
        .filter((flag) => sourceFlagsValue & flag.bit)
        .map((flag) => flag.label);
    const destinationFlags = FLAG_TONES
        .filter((flag) => destinationFlagsValue & flag.bit)
        .map((flag) => flag.label);
    return { source: sourceFlags, destination: destinationFlags };
};

const FLAG_ABBR: Record<string, string> = { FIN: 'F', SYN: 'S', RST: 'R', ACK: 'A' };

const renderFlagChips = (flags: string[]): React.ReactElement => {
    if (flags.length === 0) {
        return <span className="fws-flag-chip fws-flag-chip--none">—</span>;
    }
    return (
        <span className="fws-flag-chip-list">
            {flags.map((flag) => (
                <span key={flag} className="fws-flag-chip" title={flag} aria-label={flag}>
                    {FLAG_ABBR[flag] ?? flag}
                </span>
            ))}
        </span>
    );
};

const protoLabel = (proto: number | undefined): string => {
    if (proto === 6) return 'TCP';
    if (proto === 17) return 'UDP';
    if (proto === 1) return 'ICMP';
    if (proto === 58) return 'ICMPv6';
    return proto !== undefined ? String(proto) : '?';
};

const protoClass = (proto: number | undefined): string => {
    if (proto === 6) return 'fws-badge fws-badge--tcp';
    if (proto === 17) return 'fws-badge fws-badge--udp';
    if (proto === 1 || proto === 58) return 'fws-badge fws-badge--icmp';
    return 'fws-badge fws-badge--other';
};

const ageColorStyle = (ageMs: number): string => {
    if (ageMs < 30_000) return 'var(--fws-age-fresh)';
    if (ageMs < 300_000) return 'var(--fws-age-recent)';
    if (ageMs < 3_600_000) return 'var(--fws-age-aging)';
    if (ageMs < 21_600_000) return 'var(--fws-age-stale)';
    return 'var(--fws-age-dead)';
};

const fmtAgeDuration = (ms: number): string => {
    const s = Math.floor(ms / 1000);
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60) return `${m}m ${s % 60}s`;
    const h = Math.floor(m / 60);
    if (h < 24) return `${h}h ${m % 60}m`;
    return `${Math.floor(h / 24)}d ${h % 24}h`;
};

const isoTimeOnly = (isoStr: string): string => isoStr.slice(11, 23);

interface EnrichedRow {
    entry: FwStateEntry;
    _ageMs: number;
    _health: 'ok' | 'expired' | 'oneway' | 'halfopen';
    _proto: number | undefined;
    _srcFlags: string[];
    _dstFlags: string[];
}

const enrichRow = (entry: FwStateEntry): EnrichedRow => {
    const value = entry.value();
    const updatedNs = value?.updatedAt();
    const ageMs = updatedNs ? Math.max(0, Date.now() - Number(updatedNs / 1_000_000n)) : 0;
    const { source: srcFlags, destination: dstFlags } = decodeFlags(value?.flags());
    const proto = entry.key()?.proto();

    let health: EnrichedRow['_health'] = 'ok';
    if (entry.expired()) {
        health = 'expired';
    } else if (proto === 6 && srcFlags.includes('SYN') && !srcFlags.includes('ACK') && dstFlags.length === 0) {
        health = 'halfopen';
    } else if (!value?.packetsBackward() && (proto === 6 || proto === 17)) {
        health = 'oneway';
    }

    return {
        entry,
        _ageMs: ageMs,
        _health: health,
        _proto: proto,
        _srcFlags: srcFlags,
        _dstFlags: dstFlags,
    };
};

const ANOMALY_PRESETS = [
    { id: 'all', label: 'All', health: null as null | string, color: 'var(--fws-text-3)' },
    { id: 'expired', label: 'Expired', health: 'expired', color: 'var(--fws-red)' },
    { id: 'oneway', label: 'One-way', health: 'oneway', color: 'var(--fws-amber)' },
    { id: 'halfopen', label: 'Half-open', health: 'halfopen', color: 'var(--fws-blue)' },
];

interface DistStats {
    sample: number;
    proto: Record<string, number>;
    health: Record<string, number>;
    age: number[];
}

const computeDistStats = (rows: EnrichedRow[]): DistStats => {
    const proto: Record<string, number> = { TCP: 0, UDP: 0, ICMP: 0, OTHER: 0 };
    const health: Record<string, number> = { ok: 0, oneway: 0, halfopen: 0, expired: 0 };
    const age = [0, 0, 0, 0, 0, 0];

    for (const s of rows) {
        const p = s._proto;
        if (p === 6) proto.TCP++;
        else if (p === 17) proto.UDP++;
        else if (p === 1 || p === 58) proto.ICMP++;
        else proto.OTHER++;

        health[s._health] = (health[s._health] ?? 0) + 1;

        const a = s._ageMs;
        if (a < 10_000) age[0]++;
        else if (a < 30_000) age[1]++;
        else if (a < 300_000) age[2]++;
        else if (a < 3_600_000) age[3]++;
        else if (a < 21_600_000) age[4]++;
        else age[5]++;
    }

    return { sample: rows.length, proto, health, age };
};

const StatusDot: React.FC<{ health: EnrichedRow['_health'] }> = ({ health }) => {
    const titles: Record<string, string> = {
        ok: 'Established',
        oneway: 'One-way — no backward packets',
        halfopen: 'Half-open — SYN, no ACK',
        expired: 'Expired',
    };
    return <span className={`fws-sdot fws-sdot--${health}`} title={titles[health]} />;
};

const FLAT_COLS = ['', 'IDX', 'SOURCE', 'DESTINATION', 'PROTO', 'SRC FLAGS', 'DST FLAGS', 'ORIGIN', 'PKT →', 'PKT ←', 'AGE', 'UPDATED'];
const FLAT_COL_WIDTHS = [30, 52, 280, 280, 68, 108, 108, 80, 110, 110, 90, 148];
const FLAT_COL_ALIGNS = ['', '', '', '', 'center', '', '', '', 'right', 'right', '', ''];
const FWSTATE_STATES_TOTAL_WIDTH = FLAT_COL_WIDTHS.reduce((a, b) => a + b, 0);

const colCellStyle = (colIdx: number): React.CSSProperties => ({
    width: FLAT_COL_WIDTHS[colIdx],
    minWidth: FLAT_COL_WIDTHS[colIdx],
    flexShrink: 0,
    overflow: 'hidden',
    paddingLeft: colIdx === 0 ? 14 : 8,
    paddingRight: 8,
    display: 'flex',
    alignItems: 'center',
    justifyContent: FLAT_COL_ALIGNS[colIdx] === 'center' ? 'center' : FLAT_COL_ALIGNS[colIdx] === 'right' ? 'flex-end' : 'flex-start',
    boxSizing: 'border-box',
});

interface FlatStateRowProps {
    row: EnrichedRow;
    start: number;
    isExpired: boolean;
}

const FlatStateRow: React.FC<FlatStateRowProps> = ({ row, start, isExpired }) => {
    const key = row.entry.key();
    const value = row.entry.value();
    const source = key?.srcAddr()?.addrArray();
    const destination = key?.dstAddr()?.addrArray();
    const forward = value?.packetsForward() ?? 0n;
    const backward = value?.packetsBackward() ?? 0n;
    const updatedIso = formatNsUtc(value?.updatedAt());
    return (
        <div
            className={`fws-strow${isExpired ? ' fws-strow--expired' : ''}`}
            style={{
                position: 'absolute',
                top: start,
                left: 0,
                height: STATES_TABLE_ROW_HEIGHT,
                minWidth: FWSTATE_STATES_TOTAL_WIDTH,
                width: '100%',
                display: 'flex',
                alignItems: 'center',
                borderBottom: '1px solid var(--fws-border-soft)',
            }}
        >
            <div style={colCellStyle(0)}><StatusDot health={row._health} /></div>
            <div style={{ ...colCellStyle(1), color: 'var(--fws-text-3)', fontFamily: 'var(--fws-mono)', fontSize: 11.5 }}>{row.entry.idx()}</div>
            <div style={colCellStyle(2)}><span className="fws-pill fws-pill--src">{formatStateAddress(source) || '—'}</span></div>
            <div style={colCellStyle(3)}><span className="fws-pill fws-pill--dst">{formatStateAddress(destination) || '—'}</span></div>
            <div style={colCellStyle(4)}><span className={protoClass(row._proto)}>{protoLabel(row._proto)}</span></div>
            <div style={colCellStyle(5)}>{renderFlagChips(row._srcFlags)}</div>
            <div style={colCellStyle(6)}>{renderFlagChips(row._dstFlags)}</div>
            <div style={colCellStyle(7)}>
                {value?.external()
                    ? <span className="fws-badge fws-badge--dim">sync</span>
                    : <span className="fws-badge fws-badge--green">local</span>}
            </div>
            <div style={colCellStyle(8)}>
                <span className="fws-pktcell" title={String(forward)}>
                    <span className="fws-arrow">→</span>{fmtCompact(forward)}
                </span>
            </div>
            <div style={colCellStyle(9)}>
                <span
                    className={`fws-pktcell${backward === 0n ? ' fws-pktcell--zero' : ''}`}
                    title={String(backward)}
                >
                    <span className="fws-arrow">←</span>{fmtCompact(backward)}
                </span>
            </div>
            <div style={colCellStyle(10)}>
                <span className="fws-agecell">
                    <span className="fws-agedot" style={{ background: ageColorStyle(row._ageMs) }} />
                    {fmtAgeDuration(row._ageMs)}
                </span>
            </div>
            <div style={colCellStyle(11)}>
                <span className="fws-mono fws-updated" title={updatedIso !== '-' ? updatedIso : undefined}>
                    {updatedIso !== '-' ? isoTimeOnly(updatedIso) : '—'}
                </span>
            </div>
        </div>
    );
};

interface DistributionStripProps {
    dist: DistStats;
    mapTotal: bigint;
    collapsed: boolean;
    onToggle: () => void;
}

const DistributionStrip: React.FC<DistributionStripProps> = ({ dist, mapTotal, collapsed, onToggle }) => {
    const protoEntries = [
        { key: 'TCP', color: 'var(--fws-tcp)' },
        { key: 'UDP', color: 'var(--fws-udp)' },
        { key: 'ICMP', color: 'var(--fws-icmp)' },
        { key: 'OTHER', color: 'var(--fws-other)' },
    ];
    const sum = Math.max(1, dist.sample);
    const ageColors = [
        'var(--fws-age-fresh)', 'var(--fws-age-fresh)', 'var(--fws-age-recent)',
        'var(--fws-age-aging)', 'var(--fws-age-stale)', 'var(--fws-age-dead)',
    ];
    const ageLabels = ['<10s', '<30s', '<5m', '<1h', '<6h', '6h+'];
    const ageMax = Math.max(1, ...dist.age);

    if (collapsed) {
        return (
            <div className="fws-distrib fws-distrib--collapsed">
                <button className="fws-dcollapse fws-dcollapse--full" onClick={onToggle} title="Show overview" aria-label="Show distribution overview">
                    <span className="fws-dcollapse-label">Overview</span>
                    <span className="fws-chevron fws-chevron--up" />
                </button>
            </div>
        );
    }

    return (
        <div className="fws-distrib">
            <div className="fws-dwrap">
                <div className="fws-dblock fws-dtotal">
                    <span className="fws-dh">States in map</span>
                    <div><span className="fws-big">{fmtCompact(mapTotal)}</span></div>
                </div>

                <div className="fws-dvrule" />

                <div className="fws-dblock" style={{ flex: 1, minWidth: 240 }}>
                    <span className="fws-dh">
                        Protocol mix <em className="fws-sample">— sample of {fmtInt(dist.sample)} loaded</em>
                    </span>
                    <div className="fws-stackbar">
                        {protoEntries.map((p) => (
                            <span key={p.key} style={{ width: `${(dist.proto[p.key] / sum) * 100}%`, background: p.color }} />
                        ))}
                    </div>
                    <div className="fws-stacklegend">
                        {protoEntries.map((p) => (
                            <span key={p.key} className="fws-li">
                                <span className="fws-sw" style={{ background: p.color }} />
                                {p.key} <b>{((dist.proto[p.key] / sum) * 100).toFixed(p.key === 'TCP' || p.key === 'UDP' ? 0 : 1)}%</b>
                            </span>
                        ))}
                    </div>
                </div>

                <div className="fws-dblock">
                    <span className="fws-dh">Health <em className="fws-sample">— in loaded</em></span>
                    <div className="fws-stacklegend" style={{ marginTop: 2 }}>
                        <span className="fws-li"><span className="fws-sdot fws-sdot--ok" /> OK <b>{fmtInt(dist.health.ok ?? 0)}</b></span>
                        <span className="fws-li"><span className="fws-sdot fws-sdot--oneway" /> One-way <b>{fmtInt(dist.health.oneway ?? 0)}</b></span>
                        <span className="fws-li"><span className="fws-sdot fws-sdot--halfopen" /> Half-open <b>{fmtInt(dist.health.halfopen ?? 0)}</b></span>
                        <span className="fws-li"><span className="fws-sdot fws-sdot--expired" /> Expired <b>{fmtInt(dist.health.expired ?? 0)}</b></span>
                    </div>
                </div>

                <div className="fws-dblock">
                    <span className="fws-dh">Age</span>
                    <div className="fws-minibars">
                        {dist.age.map((v, idx) => (
                            <div key={idx} title={`${ageLabels[idx]} · ${fmtInt(v)}`}
                                className="fws-mb" style={{ height: 6 + (v / ageMax) * 28, background: ageColors[idx] }} />
                        ))}
                    </div>
                </div>
            </div>
            <button className="fws-dcollapse" onClick={onToggle} title="Hide overview" aria-label="Hide distribution overview">
                <span className="fws-chevron" />
            </button>
        </div>
    );
};

interface StatesTabBodyProps {
    currentName: string;
    mapName: string;
    statesQuery: StatesQuery;
    updateStatesQuery: (q: StatesQuery) => void;
    canLoadStates: boolean;
    stats: { ipv4?: MapStats; ipv6?: MapStats } | null;
}

const StatesTabBody: React.FC<StatesTabBodyProps> = ({
    currentName,
    mapName,
    statesQuery,
    updateStatesQuery,
    canLoadStates,
    stats,
}) => {
    const [preset, setPreset] = useState<string>('all');
    const [distCollapsed, setDistCollapsed] = useState(false);

    const [rows, setRows] = useState<EnrichedRow[]>([]);
    const [stateLoading, setStateLoading] = useState(false);
    const [stateHasMore, setStateHasMore] = useState(true);

    const rowsRef = useRef<EnrichedRow[]>([]);
    const stateLoadingRef = useRef(false);
    const stateHasMoreRef = useRef(true);
    const stateCursorRef = useRef(0n);
    const stateGenerationRef = useRef<bigint | null>(null);
    const abortRef = useRef<AbortController | null>(null);
    const requestIdRef = useRef(0);
    const inFlightKeyRef = useRef<string | null>(null);
    const lastLoadedKeyRef = useRef<string | null>(null);

    const scrollRef = useRef<HTMLDivElement | null>(null);
    const headerInnerRef = useRef<HTMLDivElement | null>(null);

    const bodyHeight = useContainerHeight(scrollRef as React.RefObject<HTMLElement | null>, 300, STATES_CURSORBAR_HEIGHT);

    const queryKey = useMemo(() => JSON.stringify({
        currentName,
        mapName,
        layerIndex: statesQuery.layerIndex,
        direction: statesQuery.direction,
        includeExpired: statesQuery.includeExpired,
    }), [currentName, mapName, statesQuery]);

    const mapTotal = stats?.[statesQuery.isIpv6 ? 'ipv6' : 'ipv4']?.totalElements() ?? 0n;

    const resetView = useCallback((clearLoading = false): void => {
        abortRef.current?.abort();
        abortRef.current = null;
        requestIdRef.current += 1;
        inFlightKeyRef.current = null;
        stateGenerationRef.current = null;
        setRows([]);
        rowsRef.current = [];
        stateCursorRef.current = 0n;
        setStateHasMore(true);
        stateHasMoreRef.current = true;
        if (clearLoading) {
            setStateLoading(false);
            stateLoadingRef.current = false;
        }
        if (scrollRef.current) {
            scrollRef.current.scrollTop = 0;
        }
    }, []);

    const loadPage = useCallback(async (reset: boolean): Promise<void> => {
        if (!canLoadStates || !currentName || !mapName) return;
        if (stateLoadingRef.current) return;
        if (!reset && !stateHasMoreRef.current) return;

        abortRef.current?.abort();
        const abort = new AbortController();
        abortRef.current = abort;
        const requestId = ++requestIdRef.current;

        setStateLoading(true);
        stateLoadingRef.current = true;

        // The selected family's standalone fwstate-map object owns the
        // table; entries are read from the map service by name.
        const request: ListEntriesRequest = {
            map_name: mapName,
            layer_index: statesQuery.layerIndex,
            include_expired: statesQuery.includeExpired,
            direction: statesQuery.direction,
            batch_size: STATES_TABLE_MAX_BATCH_SIZE,
            index: reset ? 0n : stateCursorRef.current,
        };

        let shouldMarkLoaded = true;
        try {
            const res = await API.fwstatemap.listEntriesPage(request, { signal: abort.signal });
            if (requestIdRef.current !== requestId) return;
            const generation = res.generation();
            if (stateGenerationRef.current !== null && generation !== stateGenerationRef.current) {
                shouldMarkLoaded = false;
                resetView(true);
                lastLoadedKeyRef.current = null;
                inFlightKeyRef.current = null;
                toaster.warning('fwstate-generation', 'State generation changed. Reload from start.');
            } else {
                stateGenerationRef.current = generation;
                const newEntries = Array.from({ length: res.entriesLength() }, (_, idx) => enrichRow(res.entries(idx)!));
                const nextRows = reset ? newEntries : [...rowsRef.current, ...newEntries];
                const nextCursor = res.index();
                const nextHasMore = res.hasMore();
                setRows(nextRows);
                rowsRef.current = nextRows;
                stateCursorRef.current = nextCursor;
                setStateHasMore(nextHasMore);
                stateHasMoreRef.current = nextHasMore;
            }
        } catch (err) {
            if (requestIdRef.current === requestId) {
                toaster.error('fwstate-entries', 'Failed to load fwstate-map entries', err);
            }
        }

        if (requestIdRef.current === requestId) {
            abortRef.current = null;
            if (shouldMarkLoaded) {
                lastLoadedKeyRef.current = queryKey;
            }
            inFlightKeyRef.current = null;
            setStateLoading(false);
            stateLoadingRef.current = false;
        }
    }, [canLoadStates, currentName, mapName, queryKey, resetView, statesQuery]);

    useEffect(() => {
        resetView(true);
    }, [resetView, queryKey]);

    useEffect(() => {
        return () => { abortRef.current?.abort(); };
    }, []);

    useEffect(() => {
        if (!canLoadStates || !currentName || !mapName || stateLoadingRef.current) return;
        if (lastLoadedKeyRef.current === queryKey) return;
        if (inFlightKeyRef.current === queryKey) return;
        inFlightKeyRef.current = queryKey;
        void loadPage(true);
    }, [canLoadStates, currentName, loadPage, queryKey]);

    useEffect(() => {
        if (!canLoadStates) {
            resetView(true);
        }
    }, [canLoadStates, resetView]);

    const pulledCount = rows.length;

    const dist = useMemo(() => computeDistStats(rows), [rows]);

    const presetHealth = ANOMALY_PRESETS.find((p) => p.id === preset)?.health ?? null;

    const displayRows = useMemo(() => {
        if (!presetHealth) return rows;
        return rows.filter((r) => r._health === presetHealth);
    }, [rows, presetHealth]);

    const rowVirtualizer = useVirtualizer({
        count: displayRows.length,
        getScrollElement: () => scrollRef.current,
        estimateSize: () => STATES_TABLE_ROW_HEIGHT,
        overscan: STATES_TABLE_OVERSCAN,
    });

    const virtualRows = rowVirtualizer.getVirtualItems();

    useEffect(() => {
        const lastItem = virtualRows[virtualRows.length - 1];
        if (!lastItem) return;
        if (!stateHasMoreRef.current || stateLoadingRef.current) return;
        if (lastLoadedKeyRef.current !== queryKey) return;
        if (lastItem.index >= displayRows.length - STATES_TABLE_LOAD_THRESHOLD) {
            void loadPage(false);
        }
    }, [virtualRows, displayRows.length, loadPage, queryKey]);

    useEffect(() => {
        const el = scrollRef.current;
        if (!el) return;
        const onScroll = (): void => {
            const inner = headerInnerRef.current;
            if (inner) {
                inner.style.transform = `translateX(-${el.scrollLeft}px)`;
            }
        };
        el.addEventListener('scroll', onScroll, { passive: true });
        return () => el.removeEventListener('scroll', onScroll);
    }, []);

    const handleRefreshTable = useCallback((): void => {
        lastLoadedKeyRef.current = null;
        inFlightKeyRef.current = null;
        resetView(true);
        void loadPage(true);
    }, [loadPage, resetView]);

    return (
        <div className="fws-states">
            <div className="fws-queryrow">
                <div className="fws-qfield">
                    <span className="fws-field-label">Address family</span>
                    <SegmentedRadioGroup
                        size="m"
                        value={statesQuery.isIpv6 ? 'ipv6' : 'ipv4'}
                        onUpdate={(v) => updateStatesQuery({ ...statesQuery, isIpv6: v === 'ipv6' })}
                    >
                        <SegmentedRadioGroup.Option value="ipv6" content="IPv6" />
                        <SegmentedRadioGroup.Option value="ipv4" content="IPv4" />
                    </SegmentedRadioGroup>
                </div>
                <div className="fws-qfield">
                    <span className="fws-field-label">Direction</span>
                    <Select
                        size="m"
                        value={[String(statesQuery.direction)]}
                        onUpdate={(v) => updateStatesQuery({ ...statesQuery, direction: Number(v[0] ?? 0) as Direction })}
                        options={[
                            { value: String(Direction.FORWARD), content: 'Forward' },
                            { value: String(Direction.BACKWARD), content: 'Backward' },
                        ]}
                    />
                </div>
                <div className="fws-qfield" style={{ width: 100 }}>
                    <span className="fws-field-label">State layer</span>
                    <TextInput
                        size="m"
                        type="number"
                        value={String(statesQuery.layerIndex)}
                        onUpdate={(v) => updateStatesQuery({ ...statesQuery, layerIndex: parseLayerIndex(v) })}
                    />
                </div>
                <div className="fws-qfield">
                    <span className="fws-field-label">Include expired</span>
                    <div className="fws-switch-row">
                        <Switch
                            checked={statesQuery.includeExpired}
                            onUpdate={(v) => updateStatesQuery({ ...statesQuery, includeExpired: v })}
                        />
                    </div>
                </div>
            </div>

            <div className="fws-viewbar">
                <span className="fws-vb-label">Highlight in loaded rows</span>
                <div className="fws-presets">
                    {ANOMALY_PRESETS.map((p) => {
                        const cnt = p.health ? (dist.health[p.health] ?? 0) : dist.sample;
                        return (
                            <button
                                key={p.id}
                                className={`fws-preset-btn${preset === p.id ? ' fws-preset-btn--on' : ''}`}
                                onClick={() => setPreset(p.id)}
                            >
                                <span className="fws-dot" style={{ background: p.color }} />
                                {p.label}
                                <span className="fws-n">{fmtInt(cnt)}</span>
                            </button>
                        );
                    })}
                </div>
                <div style={{ flex: 1 }} />
                <span className="fws-scope-note" title="No server-side filter API: presets and highlights only scan the rows already pulled through the cursor.">
                    <svg className="fws-ic" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
                        <circle cx="12" cy="12" r="9"/><path d="M12 16v-4M12 8h.01"/>
                    </svg>
                    filters scan loaded rows only
                </span>
            </div>

            <DistributionStrip
                dist={dist}
                mapTotal={mapTotal}
                collapsed={distCollapsed}
                onToggle={() => setDistCollapsed((v) => !v)}
            />

            <div className="fws-tablezone">
                <div className="fws-tblshell">
                    <div className="fws-tblheader">
                        <div
                            ref={headerInnerRef}
                            style={{ display: 'flex', minWidth: FWSTATE_STATES_TOTAL_WIDTH, height: '100%', alignItems: 'center', willChange: 'transform' }}
                        >
                            {FLAT_COLS.map((col, colIdx) => (
                                <div
                                    key={`th-${colIdx}`}
                                    style={{
                                        width: FLAT_COL_WIDTHS[colIdx],
                                        minWidth: FLAT_COL_WIDTHS[colIdx],
                                        flexShrink: 0,
                                        textAlign: (FLAT_COL_ALIGNS[colIdx] as React.CSSProperties['textAlign']) || 'left',
                                        paddingLeft: colIdx === 0 ? 14 : 8,
                                        paddingRight: 8,
                                        boxSizing: 'border-box',
                                    }}
                                    className="fws-th"
                                >
                                    {col}
                                </div>
                            ))}
                        </div>
                    </div>

                    <div
                        className="fws-tablescroll"
                        ref={scrollRef}
                        style={{ flex: '0 0 auto', height: bodyHeight, overflowY: 'auto' }}
                    >
                        {displayRows.length === 0 && !stateLoading && (
                            <div className="fws-tableempty">
                                {canLoadStates
                                    ? preset !== 'all'
                                        ? (
                                            <>
                                                <div>No <b>{ANOMALY_PRESETS.find((p) => p.id === preset)?.label}</b> states in {fmtInt(pulledCount)} loaded rows.</div>
                                                <div style={{ display: 'flex', gap: 8 }}>
                                                    <Button size="s" onClick={() => setPreset('all')}>Show all</Button>
                                                    {stateHasMore && (
                                                        <Button size="s" view="outlined" onClick={() => { void loadPage(false); }}>Pull more rows</Button>
                                                    )}
                                                </div>
                                            </>
                                        )
                                        : <div>{pulledCount === 0 ? 'Loading states…' : 'No states found.'}</div>
                                    : <div>This FWState config names no linked map for the selected family — states are not available.</div>
                                }
                            </div>
                        )}

                        {displayRows.length > 0 && (
                            <div
                                style={{
                                    height: rowVirtualizer.getTotalSize(),
                                    minWidth: FWSTATE_STATES_TOTAL_WIDTH,
                                    position: 'relative',
                                }}
                            >
                                {virtualRows.map((virtualRow) => {
                                    const row = displayRows[virtualRow.index];
                                    if (!row) return null;
                                    return (
                                        <FlatStateRow
                                            key={row.entry.idx()}
                                            row={row}
                                            start={virtualRow.start}
                                            isExpired={row.entry.expired()}
                                        />
                                    );
                                })}
                            </div>
                        )}
                    </div>
                </div>
            </div>

            <div className="fws-cursorbar">
                <div className="fws-pulled">
                    <span>Pulled <b>{fmtInt(pulledCount)}</b> states</span>
                    <span className="fws-hint">of</span>
                    <span>≈ <b>{fmtCompact(mapTotal)}</b> in map</span>
                    {presetHealth && (
                        <span className="fws-showing">
                            · showing <b>{fmtInt(displayRows.length)}</b> {ANOMALY_PRESETS.find((p) => p.id === preset)?.label?.toLowerCase()}
                        </span>
                    )}
                </div>
                {stateHasMore ? (
                    <Button
                        size="s"
                        loading={stateLoading}
                        onClick={() => { void loadPage(false); }}
                    >
                        Pull more
                    </Button>
                ) : (
                    <span className="fws-endcap">— cursor exhausted —</span>
                )}
                <div style={{ flex: 1 }} />
                <button
                    className="fws-preset-btn"
                    title="Refresh table"
                    aria-label="Refresh table"
                    onClick={handleRefreshTable}
                >
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
                        <path d="M21 12a9 9 0 1 1-3-6.7L21 8M21 3v5h-5"/>
                    </svg>
                </button>
            </div>
        </div>
    );
};

interface MapNameFieldProps {
    label: string;
    kind: MapKind;
    inputId: string;
    datalistId: string;
    value: string;
    /** Names of this field's family only, feeding the suggestions. */
    familyMapNames: string[];
    /** Every known map's kind keyed by name, scoping existence checks. */
    mapKinds: ReadonlyMap<string, MapKind>;
    busy: boolean;
    error?: string;
    placeholder: string;
    onUpdate: (value: string) => void;
    /** Stash size in bytes; empty selects the service default. */
    stashSize: string;
    onStashSizeUpdate: (value: string) => void;
    onCreate: (name: string, kind: MapKind, stashSize?: bigint) => void;
    onDeleteRequest: (name: string, kind: MapKind) => void;
}

// One family's map-name field: free-text input with this family's map
// names as datalist suggestions, plus the create and delete affordances.
//
// Existence is scoped to the field's family: a name registered for a
// map of another kind neither enables delete here nor allows creating a
// same name (the registry's namespace spans every kind).
const MapNameField: React.FC<MapNameFieldProps> = ({
    label,
    kind,
    inputId,
    datalistId,
    value,
    familyMapNames,
    mapKinds,
    busy,
    error,
    placeholder,
    onUpdate,
    stashSize,
    onStashSizeUpdate,
    onCreate,
    onDeleteRequest,
}) => {
    const stashSizeError = isValidStashSizeInput(stashSize) ? undefined : 'a byte count';
    const knownKind = value !== '' ? mapKinds.get(value) : undefined;
    const exists = knownKind === kind;
    const existsOtherKind = knownKind !== undefined && knownKind !== kind;
    // How the titles name the map of another kind that holds the name,
    // and where the reader manages that map.
    //
    // The page creates and deletes a map only from the field of its own
    // family, so a nat64 session map, or one of a kind this page does
    // not know, is left to the CLI.
    const heldAs = knownKind === MapKind.V4
        ? 'an IPv4 map'
        : knownKind === MapKind.V6
            ? 'an IPv6 map'
            : knownKind === MapKind.NAT64
                ? 'a nat64 session map'
                : 'a map of a kind this page does not know';
    const managed = knownKind === MapKind.V4 || knownKind === MapKind.V6
        ? "beside that family's field"
        : 'with yanet-cli-fwstatemap';
    const createTitle = value === ''
        ? 'Type a map name to create it'
        : existsOtherKind
            ? `Name "${value}" is already used by ${heldAs}`
            : exists
                ? `Map "${value}" already exists`
                : `Create map "${value}" with default sizing`;
    const deleteTitle = value === ''
        ? 'Enter the name of an existing map'
        : existsOtherKind
            ? `Map "${value}" is ${heldAs}; manage it ${managed}`
            : exists
                ? `Delete map "${value}"`
                : `No map named "${value}" exists`;

    return (
        <div className="fwstate-map-field">
            <label className="fwstate-map-field__label" htmlFor={inputId}>
                <Text variant="caption-2" color="secondary">{label}</Text>
            </label>
            <div className="fwstate-map-field__row">
                <div className="fwstate-map-field__input">
                    <TextInput
                        id={inputId}
                        controlProps={{ list: datalistId }}
                        value={value}
                        onUpdate={onUpdate}
                        error={error}
                        placeholder={placeholder}
                    />
                    <datalist id={datalistId}>
                        {familyMapNames.map((name) => (
                            <option key={name} value={name} />
                        ))}
                    </datalist>
                </div>
                <div className="fwstate-map-field__stash">
                    <TextInput
                        type="number"
                        size="s"
                        value={stashSize}
                        onUpdate={onStashSizeUpdate}
                        error={stashSizeError}
                        placeholder="3648"
                        disabled={busy || knownKind !== undefined}
                        controlProps={{
                            'aria-label': 'Stash size in bytes of the new map',
                            title: 'Stash size in bytes used only when the create button makes a new map: each worker\'s sync stash buffer, one 57-byte record per stateful packet per round. Empty or 0 selects room for 64 records (3648 bytes); at most 1048576. An existing map keeps the size it was created with.',
                        }}
                    />
                </div>
                <div className="fwstate-map-field__actions">
                    <button
                        type="button"
                        className="yn-table-action-btn"
                        title={createTitle}
                        aria-label={createTitle}
                        disabled={busy || value === '' || knownKind !== undefined || !isValidStashSizeInput(stashSize)}
                        onClick={() => onCreate(value, kind, parseStashSizeInput(stashSize))}
                    >
                        <Icon data={Plus} size={16} />
                    </button>
                    <button
                        type="button"
                        className="yn-table-action-btn yn-table-action-btn--delete"
                        title={deleteTitle}
                        aria-label={deleteTitle}
                        disabled={busy || !exists}
                        onClick={() => onDeleteRequest(value, kind)}
                    >
                        <TrashIcon />
                    </button>
                </div>
            </div>
        </div>
    );
};

const FWStatePage: React.FC = () => {
    const [params] = useSearchParams();
    const receive = params.get('receive') === 'true';
    return <FWStateConfigs key={String(receive)} receive={receive} />;
};

const FWStateConfigs: React.FC<{ receive: boolean }> = ({ receive }) => {
    const moduleType = receive ? 'fwstate-receive' : 'fwstate';
    const navigate = useNavigate();
    const [searchParams, setSearchParams] = useSearchParams();
    const [loading, setLoading] = useState(true);
    const [activeSubTab, setActiveSubTab] = useState<StateSubTab>(() => getStateSubTab(searchParams));
    const [configs, setConfigs] = useState<Record<string, DraftConfig>>({});
    // Map names as published on the server, per config: live reads (stats,
    // states) follow the saved linkage, not an unsaved rename in the form.
    const [serverMapNames, setServerMapNames] = useState<Record<string, { v4: string; v6: string }>>({});
    const [dirtyConfigs, setDirtyConfigs] = useState<Set<string>>(new Set());
    const [stats, setStats] = useState<{ ipv4?: MapStats; ipv6?: MapStats } | null>(null);
    const [statsFailed, setStatsFailed] = useState(false);
    const [addConfigOpen, setAddConfigOpen] = useState(false);
    const [deleteConfigOpen, setDeleteConfigOpen] = useState(false);
    // Names of every standalone map the service knows, with each name's
    // kind: the per-family views feed the two name fields' suggestions
    // and family-scoped existence checks.
    const [mapKinds, setMapKinds] = useState<Map<string, MapKind>>(new Map());
    const mapNames = useMemo(() => Array.from(mapKinds.keys()).sort(compareNatural), [mapKinds]);
    const [mapMutationBusy, setMapMutationBusy] = useState(false);
    const [deleteMapTarget, setDeleteMapTarget] = useState<{ name: string; kind: MapKind } | null>(null);
    // Per-family draft for the optional stash-size input beside each
    // map-name field; it only feeds the next create call, never a saved config.
    const [stashSizeDraftV4, setStashSizeDraftV4] = useState('');
    const [stashSizeDraftV6, setStashSizeDraftV6] = useState('');

    const configsRef = useRef(configs);
    const dirtyConfigsRef = useRef(dirtyConfigs);
    const statsRequestIdRef = useRef(0);

    const configNames = useMemo(() => Object.keys(configs).sort((a, b) => compareNatural(a, b)), [configs]);
    const queryConfig = useMemo(() => searchParams.get(QP_CONFIG), [searchParams]);
    const currentName = useMemo(() => {
        if (queryConfig && (loading || configNames.includes(queryConfig))) {
            return queryConfig;
        }
        return configNames[0] || '';
    }, [configNames, queryConfig, loading]);
    const current = configs[currentName];
    const currentServerMapNames = serverMapNames[currentName];
    const canLoadStates = Boolean(currentName && current && !current.isLocalOnly);
    const currentIsDirty = dirtyConfigs.has(currentName);
    const anyDirty = dirtyConfigs.size > 0;

    const { updateParams } = useSearchParamHelpers(setSearchParams);

    const updateActiveConfig = useCallback((name: string): void => {
        updateParams({ [QP_CONFIG]: name || null });
    }, [updateParams]);

    useTabCycle({
        tabs: configNames,
        activeTab: currentName,
        onSelect: updateActiveConfig,
        enabled: !loading,
    });

    const updateActiveSubTab = useCallback((tab: StateSubTab): void => {
        updateParams({ [QP_TAB]: tab });
    }, [updateParams]);

    const statesQuery = useMemo(() => getStatesQuery(searchParams), [searchParams]);
    const updateStatesQuery = useCallback((query: StatesQuery): void => {
        updateParams(getStatesQueryParamValues(query));
    }, [updateParams]);
    const statesQueryParamUpdates = useMemo(() => getStatesQueryParamUpdates(searchParams, statesQuery), [searchParams, statesQuery]);

    useEffect(() => {
        const updates: Record<string, string | null> = { ...statesQueryParamUpdates };
        const activeTab = getStateSubTab(searchParams);
        if (activeSubTab !== activeTab) {
            setActiveSubTab(activeTab);
        }
        if (activeTab !== searchParams.get(QP_TAB)) {
            updates[QP_TAB] = activeTab;
        }
        if (!loading) {
            if (!currentName) {
                if (searchParams.get(QP_CONFIG) !== null) {
                    updates[QP_CONFIG] = null;
                }
            } else if (queryConfig !== currentName) {
                updates[QP_CONFIG] = currentName;
            }
        }
        if (Object.keys(updates).length > 0) {
            updateParams(updates);
        }
    }, [activeSubTab, configNames.length, currentName, loading, queryConfig, searchParams, statesQueryParamUpdates, updateParams]);

    useUnsavedChangesBlocker(anyDirty);

    useEffect(() => { configsRef.current = configs; }, [configs]);
    useEffect(() => { dirtyConfigsRef.current = dirtyConfigs; }, [dirtyConfigs]);

    const loadAll = useCallback(async (options?: { preserveDirty?: boolean; skipDirtyNames?: Set<string> }): Promise<void> => {
        setLoading(true);
        try {
            const [fwConfigs, inventoryNames] = await Promise.all([
                API.fwstate.listConfigs(undefined, receive),
                inventoryConfigNames(moduleType),
            ]);
            const fwNames = unionConfigNames(fwConfigs, inventoryNames);
            const fwFull = await loadKnownConfigs(
                fwNames,
                async (name) => ({ name, config: await API.fwstate.showConfig({ name, receive }) }),
                { onDropped: warnConfigsUnknown('fwstate-configs-unknown', 'fwstate') },
            );
            const nextConfigs: Record<string, DraftConfig> = {};
            const nextServerMapNames: Record<string, { v4: string; v6: string }> = {};
            fwFull.forEach(({ name, config }) => {
                nextConfigs[name] = toDraftConfig(config, false);
                nextServerMapNames[name] = {
                    v4: nextConfigs[name].mapNameV4,
                    v6: nextConfigs[name].mapNameV6,
                };
            });
            // Replace the record wholesale so configs absent from this load drop out.
            setServerMapNames(nextServerMapNames);

            if (options?.preserveDirty) {
                const dirtySnapshot = dirtyConfigsRef.current;
                const configSnapshot = configsRef.current;
                const skipDirtyNames = options.skipDirtyNames ?? new Set<string>();
                const preservedDirtyNames = new Set(
                    Array.from(dirtySnapshot).filter((name) => !skipDirtyNames.has(name))
                );
                const mergedConfigs: Record<string, DraftConfig> = { ...nextConfigs };
                Object.entries(configSnapshot).forEach(([name, draft]) => {
                    if (preservedDirtyNames.has(name) || (draft.isLocalOnly && !nextConfigs[name] && !skipDirtyNames.has(name))) {
                        mergedConfigs[name] = draft;
                    }
                });
                setConfigs(mergedConfigs);
                setDirtyConfigs(new Set(Array.from(preservedDirtyNames).filter((name) => Boolean(mergedConfigs[name]))));
            } else {
                setConfigs(nextConfigs);
                setDirtyConfigs(new Set());
            }
        } catch (err) {
            toaster.error('fwstate-load', 'Failed to load FWState data', err);
        } finally {
            setLoading(false);
        }
    }, [moduleType, receive]);

    useEffect(() => {
        void loadAll();
    }, [loadAll]);

    useEffect(() => {
        const requestId = ++statsRequestIdRef.current;
        setStats(null);
        setStatsFailed(false);
        // current is undefined while a deep link (?config=name) loads: the
        // name is known before the configs map fills in.
        if (!currentName || !current || current.isLocalOnly) return;
        // Both linked map objects own the state tables; read each family's
        // stats from the map service by published name.
        //
        // An empty name links no map for that family and stays silent; a
        // failed read is surfaced as a warning instead of passing for an
        // empty map.
        const readStats = (name: string): Promise<{ stats: MapStats | undefined; failed: boolean }> =>
            name
                ? API.fwstatemap.getMapStats({ name })
                    .then((res) => ({ stats: res.stats() ?? undefined, failed: false }))
                    .catch(() => ({ stats: undefined, failed: true }))
                : Promise.resolve({ stats: undefined, failed: false });
        Promise.all([
            readStats(currentServerMapNames?.v4 ?? ''),
            readStats(currentServerMapNames?.v6 ?? ''),
        ]).then(([ipv4, ipv6]) => {
            if (statsRequestIdRef.current !== requestId) return;
            setStats({ ipv4: ipv4.stats, ipv6: ipv6.stats });
            setStatsFailed(ipv4.failed || ipv6.failed);
        });
    }, [currentName, current?.isLocalOnly, currentServerMapNames?.v4, currentServerMapNames?.v6]);

    const hasOtherDirtyConfigs = useCallback((name: string): boolean => {
        return Array.from(dirtyConfigs).some((dirtyName) => dirtyName !== name);
    }, [dirtyConfigs]);

    // Only this component's map-name state is replaced on refresh; config
    // drafts and dirty flags are never touched here.
    const refreshMapNames = useCallback(async (): Promise<void> => {
        try {
            setMapKinds(await API.fwstatemap.listMaps());
        } catch (err) {
            toaster.error('fwstate-map-list', 'Failed to load fwstate-map list', err);
        }
    }, []);

    // The name list feeds the configuration tab's suggestions and button
    // guards, so it loads on every entry into that tab, not on a timer.
    useEffect(() => {
        if (activeSubTab !== 'configuration') return;
        void refreshMapNames();
    }, [activeSubTab, refreshMapNames]);

    // Creating a map provisions the object only: the name field already
    // holds the value, so the config draft stays clean until saved apart.
    const handleCreateMap = async (name: string, kind: MapKind, stashSize?: bigint): Promise<void> => {
        setMapMutationBusy(true);
        try {
            await API.fwstatemap.createMap({ name, kind, stash_size: stashSize });
            toaster.success(
                'fwstate-map-create',
                stashSize
                    ? `Map "${name}" created with a ${stashSize}-byte stash.`
                    : `Map "${name}" created with default sizing.`,
            );
            if (kind === MapKind.V4) setStashSizeDraftV4(''); else setStashSizeDraftV6('');
            await refreshMapNames();
        } catch (err) {
            toaster.error('fwstate-map-create', `Failed to create map "${name}"`, err);
        } finally {
            setMapMutationBusy(false);
        }
    };

    const requestDeleteMap = (name: string, kind: MapKind): void => {
        setDeleteMapTarget({ name, kind });
    };

    const handleDeleteMap = async (): Promise<void> => {
        const target = deleteMapTarget;
        if (!target || mapMutationBusy) return;
        setMapMutationBusy(true);
        try {
            await API.fwstatemap.deleteMap({ name: target.name });
            toaster.success('fwstate-map-delete', `Map "${target.name}" deleted.`);
            setDeleteMapTarget(null);
            await refreshMapNames();
        } catch (err) {
            // A refusal while a published module links the map arrives as
            // this error; the modal stays open so the toast can explain it.
            toaster.error('fwstate-map-delete', `Failed to delete map "${target.name}"`, err);
        } finally {
            setMapMutationBusy(false);
        }
    };

    const { configs: cachedConfigs, write: writeCache } = useConfigListCache(moduleType);

    // Cache config names so the config tab strip renders instantly on
    // remount instead of blanking while ListConfigs refetches.
    useEffect(() => {
        if (!loading && configNames.length > 0) {
            writeCache({
                configs: configNames,
                counts: {},
            });
        }
    }, [loading, configNames, writeCache]);

    const updateCurrent = (patch: Partial<DraftConfig>): void => {
        if (!currentName) return;
        setConfigs((prev) => ({ ...prev, [currentName]: { ...prev[currentName], ...patch } }));
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const updateEndpoint = (index: number, patch: Partial<DraftSyncEndpoint>): void => {
        if (!currentName) return;
        setConfigs((prev) => ({
            ...prev,
            [currentName]: {
                ...prev[currentName],
                endpoints: prev[currentName].endpoints.map((endpoint, idx) => (idx === index ? { ...endpoint, ...patch } : endpoint)),
            },
        }));
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const addEndpoint = (): void => {
        if (!currentName) return;
        setConfigs((prev) => {
            const currentConfig = prev[currentName];
            return { ...prev, [currentName]: { ...currentConfig, endpoints: [...currentConfig.endpoints, emptyDraftSyncEndpoint()] } };
        });
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const removeEndpoint = (index: number): void => {
        if (!currentName) return;
        setConfigs((prev) => ({
            ...prev,
            [currentName]: {
                ...prev[currentName],
                endpoints: prev[currentName].endpoints.filter((_, idx) => idx !== index),
            },
        }));
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const updateListener = (index: number, patch: Partial<DraftSyncListener>): void => {
        if (!currentName) return;
        setConfigs((prev) => ({
            ...prev,
            [currentName]: {
                ...prev[currentName],
                listeners: prev[currentName].listeners.map((listener, idx) => (idx === index ? { ...listener, ...patch } : listener)),
            },
        }));
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const addListener = (): void => {
        if (!currentName) return;
        setConfigs((prev) => {
            const currentConfig = prev[currentName];
            return { ...prev, [currentName]: { ...currentConfig, listeners: [...currentConfig.listeners, emptyDraftSyncListener()] } };
        });
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const removeListener = (index: number): void => {
        if (!currentName) return;
        setConfigs((prev) => ({
            ...prev,
            [currentName]: {
                ...prev[currentName],
                listeners: prev[currentName].listeners.filter((_, idx) => idx !== index),
            },
        }));
        setDirtyConfigs((prev) => new Set(prev).add(currentName));
    };

    const validateCurrent = (): boolean => {
        if (!current) return false;
        const durationFields = [current.tcpSynAck, current.tcpSyn, current.tcpFin, current.tcp, current.udp, current.defaultTimeout];
        const configuredEndpoints = current.endpoints.filter(isDraftEndpointConfigured);
        const configuredListeners = current.listeners.filter(isDraftListenerConfigured);
        if (currentServerMapNames?.v4 && current.mapNameV4 === '') return false;
        if (currentServerMapNames?.v6 && current.mapNameV6 === '') return false;
        if (configuredEndpoints.some((endpoint) => (
            !isValidEndpointSourceAddress(endpoint.src) ||
            !isValidSyncAddress(endpoint.dst) ||
            (endpoint.mode !== 'PIPELINE' && !endpoint.device) ||
            parseEndpointPort(endpoint.port) === null
        ))) return false;
        if (configuredListeners.some((listener) => (
            !isValidSyncAddress(listener.dst) ||
            parseEndpointPort(listener.port) === null
        ))) return false;
        if (durationFields.some((value) => parseDurationToNs(value) === null)) return false;
        if (!isValidSyncMtuInput(current.syncMtu)) return false;
        return true;
    };

    const handleSave = async (): Promise<void> => {
        if (!current) return;
        if (hasOtherDirtyConfigs(currentName)) {
            toaster.error('fwstate-dirty-save', 'Save blocked: there are unsaved changes in other configs.');
            return;
        }
        if (!validateCurrent()) {
            toaster.error('fwstate-validate', 'Invalid FWState form fields');
            return;
        }
        const requestName = currentName;
        const configuredEndpoints = current.endpoints.filter(isDraftEndpointConfigured);
        const configuredListeners = current.listeners.filter(isDraftListenerConfigured);
        // Both lists are always carried whole: an empty list clears it on
        // the server.
        const syncConfig = {
            endpoints: configuredEndpoints.map((endpoint) => ({
                src_addr: endpoint.src,
                dst_addr: endpoint.dst,
                port: parseEndpointPort(endpoint.port) ?? 0,
                mode: endpoint.mode,
                device: endpoint.mode === 'PIPELINE' ? undefined : endpoint.device,
            })),
            listeners: configuredListeners.map((listener) => ({
                dst_addr: listener.dst,
                port: parseEndpointPort(listener.port) ?? 0,
            })),
            tcp_syn_ack: parseDurationToNs(current.tcpSynAck) ?? undefined,
            tcp_syn: parseDurationToNs(current.tcpSyn) ?? undefined,
            tcp_fin: parseDurationToNs(current.tcpFin) ?? undefined,
            tcp: parseDurationToNs(current.tcp) ?? undefined,
            udp: parseDurationToNs(current.udp) ?? undefined,
            default: parseDurationToNs(current.defaultTimeout) ?? undefined,
            sync_mtu: parseSyncMtuInput(current.syncMtu) ?? undefined,
        };
        try {
            await API.fwstate.updateConfig({
                receive,
                name: requestName,
                map_name_v4: current.mapNameV4,
                map_name_v6: current.mapNameV6,
                sync_config: syncConfig,
            });
            toaster.success('fwstate-save', `Config "${requestName}" saved.`);
            setDirtyConfigs((prev) => {
                const next = new Set(prev);
                next.delete(currentName);
                return next;
            });
            await loadAll({ preserveDirty: true, skipDirtyNames: new Set([currentName]) });
        } catch (err) {
            toaster.error('fwstate-save-error', 'Failed to save FWState config', err);
        }
    };

    const handleDeleteConfig = async (): Promise<void> => {
        if (!currentName) return;
        if (hasOtherDirtyConfigs(currentName)) {
            toaster.error('fwstate-dirty-delete', 'Delete blocked: there are unsaved changes in other configs.');
            return;
        }
        if (current?.isLocalOnly) {
            setConfigs((prev) => {
                const next = { ...prev };
                delete next[currentName];
                return next;
            });
            setDirtyConfigs((prev) => {
                const next = new Set(prev);
                next.delete(currentName);
                return next;
            });
            const remainingNames = configNames.filter((name) => name !== currentName);
            updateActiveConfig(remainingNames[0] ?? '');
            setDeleteConfigOpen(false);
            return;
        }
        try {
            await API.fwstate.deleteConfig({ name: currentName, receive });
            setDeleteConfigOpen(false);
            await loadAll({ preserveDirty: true, skipDirtyNames: new Set([currentName]) });
        } catch (err) {
            toaster.error('fwstate-delete-error', 'Failed to delete FWState config', err);
        }
    };

    const handleOpenAcl = useCallback((aclName?: string): void => {
        if (anyDirty && !window.confirm('You have unsaved changes. Leave this page anyway?')) {
            return;
        }
        navigate(aclName ? `/modules/acl?config=${encodeURIComponent(aclName)}` : '/modules/acl');
    }, [anyDirty, navigate]);

    const commands = useMemo((): Command[] => {
        const list: Command[] = [
            {
                id: '__add_config',
                icon: '▤',
                label: 'Add config',
                sub: 'Create a new FWState configuration',
                keywords: 'add config create new',
                onSelect: () => setAddConfigOpen(true),
            },
        ];
        if (currentIsDirty) {
            list.push({
                id: '__save',
                icon: '✓',
                label: 'Save config',
                sub: `Save "${currentName}"`,
                keywords: 'save commit apply',
                onSelect: () => { void handleSave(); },
            });
        }
        if (current) {
            list.push({
                id: '__delete_config',
                icon: '✕',
                label: 'Delete config',
                sub: `Delete "${currentName}"`,
                keywords: 'delete remove config',
                onSelect: () => setDeleteConfigOpen(true),
            });
        }
        for (const name of configNames) {
            if (name === currentName) continue;
            list.push({
                id: `__config_${name}`,
                icon: '⇥',
                label: `Switch to config ${name}`,
                sub: dirtyConfigs.has(name) ? 'unsaved changes' : undefined,
                keywords: `switch config tab ${name}`,
                onSelect: () => updateActiveConfig(name),
            });
        }
        for (const tab of STATE_SUB_TABS) {
            list.push({
                id: `__subtab_${tab.id}`,
                icon: '→',
                label: `Go to ${tab.label}`,
                keywords: `tab ${tab.id} ${tab.label}`,
                onSelect: () => updateActiveSubTab(tab.id),
            });
        }
        list.push({
            id: '__states_ipv4',
            icon: '4',
            label: 'States: filter IPv4',
            keywords: 'states filter ipv4 family',
            onSelect: () => updateStatesQuery({ ...statesQuery, isIpv6: false }),
        });
        list.push({
            id: '__states_ipv6',
            icon: '6',
            label: 'States: filter IPv6',
            keywords: 'states filter ipv6 family',
            onSelect: () => updateStatesQuery({ ...statesQuery, isIpv6: true }),
        });
        list.push({
            id: '__states_expired',
            icon: '⏱',
            label: 'States: toggle include-expired',
            sub: statesQuery.includeExpired ? 'Currently: on' : 'Currently: off',
            keywords: 'states expired toggle include',
            onSelect: () => updateStatesQuery({ ...statesQuery, includeExpired: !statesQuery.includeExpired }),
        });
        list.push({
            id: '__open_acl',
            icon: '↗',
            label: 'Open ACL module',
            keywords: 'acl module open navigate',
            onSelect: () => handleOpenAcl(),
        });
        return list;
    }, [
        current,
        currentName,
        currentIsDirty,
        configNames,
        dirtyConfigs,
        statesQuery,
        handleSave,
        updateActiveConfig,
        updateActiveSubTab,
        updateStatesQuery,
        handleOpenAcl,
    ]);

    const contribution = useMemo<PagePaletteContribution>(() => ({
        commands,
        placeholder: 'Search FWState actions…',
    }), [commands]);
    usePageContribution(contribution);

    const statsRows = useMemo(() => {
        const row = (label: string, getter: (s: MapStats | undefined) => string | number) => ({
            label,
            ipv4: getter(stats?.ipv4),
            ipv6: getter(stats?.ipv6),
        });
        return [
            row('Index slots', (s) => s?.indexSize() ?? '-'),
            row('Overflow buckets', (s) => s?.extraBucketCount() ?? '-'),
            row('Max chain', (s) => s?.maxChainLength() ?? '-'),
            row('Layers', (s) => s?.layerCount() ?? '-'),
            row('Parked layers', (s) => s?.staleLayerCount() ?? '-'),
            row('State entries', (s) => s?.totalElements().toString() ?? '-'),
            row('Max deadline', (s) => formatNsUtc(s?.maxDeadline())),
            row('Memory used', (s) => formatMemoryBytes(s?.memoryUsed())),
        ];
    }, [stats]);

    const statsNote = stats?.ipv4?.note() || stats?.ipv6?.note() || '';

    const totalStatesV4 = stats?.ipv4?.totalElements() ?? 0n;
    const totalStatesV6 = stats?.ipv6?.totalElements() ?? 0n;
    const totalStates = totalStatesV4 + totalStatesV6;

    const subTabHeaderAction = activeSubTab === 'configuration' ? (
        <>
            <button
                type="button"
                className="yn-table-action-btn yn-table-action-btn--save"
                title="Save config"
                aria-label="Save config"
                disabled={!currentIsDirty}
                onClick={handleSave}
            >
                <SaveIcon />
            </button>
            <button
                type="button"
                className="yn-table-action-btn yn-table-action-btn--delete"
                title="Delete config"
                aria-label="Delete config"
                disabled={!current}
                onClick={() => setDeleteConfigOpen(true)}
            >
                <TrashIcon />
            </button>
        </>
    ) : null;

    const pageHeader = (
        <CommandPaletteHeader
            title={receive ? "FWState Receive" : "FWState"}
            placeholder="Search FWState actions…"
            actions={<>
                <Button disabled={anyDirty} onClick={() => updateParams({ receive: receive ? null : 'true', [QP_CONFIG]: null })}>
                    {receive ? 'Manage local state' : 'Manage receivers'}
                </Button>
                <Button view="action" onClick={() => setAddConfigOpen(true)}>
                    <Icon data={Plus} size={16} />
                    Add Config
                </Button>
            </>}
        />
    );

    // While a warm cache exists, keep the config tab strip mounted from cached
    // names so it does not blink on remount; only the body reloads.
    const tabConfigs = loading ? cachedConfigs : configNames;

    if (loading && cachedConfigs.length === 0) {
        return <PageLayout header={pageHeader} className="yn-flat-layout"><PageLoader loading size="l" /></PageLayout>;
    }

    const configurationTab = current && (() => {
        const mapNameV4Error = currentServerMapNames?.v4 && current.mapNameV4 === '' ? 'Linked map cannot be cleared' : undefined;
        const mapNameV6Error = currentServerMapNames?.v6 && current.mapNameV6 === '' ? 'Linked map cannot be cleared' : undefined;
        const endpointErrors = current.endpoints.map((endpoint) => {
            if (!isDraftEndpointConfigured(endpoint)) return {};
            return {
                src: !isValidEndpointSourceAddress(endpoint.src) ? 'Non-multicast IPv6 source required' : undefined,
                dst: !isValidSyncAddress(endpoint.dst) ? 'Non-mapped IPv6 required' : undefined,
                device: endpoint.mode !== 'PIPELINE' && !endpoint.device ? 'Required' : undefined,
                port: parseEndpointPort(endpoint.port) === null ? 'Integer 1..65535' : undefined,
            };
        });
        const listenerErrors = current.listeners.map((listener) => {
            if (!isDraftListenerConfigured(listener)) return {};
            return {
                dst: !isValidSyncAddress(listener.dst) ? 'Non-mapped IPv6 required' : undefined,
                port: parseEndpointPort(listener.port) === null ? 'Integer 1..65535' : undefined,
            };
        });
        const syncMtuError = !isValidSyncMtuInput(current.syncMtu) ? 'Integer 0..65535' : undefined;

        return (
            <div className="fwstate-config-panel">
                <div className="fwstate-settings-top-row">
                    <div className="fwstate-config-section">
                        <div className="fwstate-config-section__head">
                            <Text variant="subheader-2">State maps</Text>
                        </div>
                        <div className="fwstate-field-grid fwstate-field-grid--map">
                            <MapNameField
                                label="IPv4 map name (optional)"
                                kind={MapKind.V4}
                                inputId="fwstate-map-name-v4"
                                datalistId="fwstate-map-options-v4"
                                value={current.mapNameV4}
                                familyMapNames={mapNames.filter((name) => mapKinds.get(name) === MapKind.V4)}
                                mapKinds={mapKinds}
                                busy={mapMutationBusy}
                                error={mapNameV4Error}
                                placeholder="fwstate-map-v4"
                                onUpdate={(mapNameV4) => updateCurrent({ mapNameV4 })}
                                stashSize={stashSizeDraftV4}
                                onStashSizeUpdate={setStashSizeDraftV4}
                                onCreate={handleCreateMap}
                                onDeleteRequest={requestDeleteMap}
                            />
                            <MapNameField
                                label="IPv6 map name (optional)"
                                kind={MapKind.V6}
                                inputId="fwstate-map-name-v6"
                                datalistId="fwstate-map-options-v6"
                                value={current.mapNameV6}
                                familyMapNames={mapNames.filter((name) => mapKinds.get(name) === MapKind.V6)}
                                mapKinds={mapKinds}
                                busy={mapMutationBusy}
                                error={mapNameV6Error}
                                placeholder="fwstate-map-v6"
                                onUpdate={(mapNameV6) => updateCurrent({ mapNameV6 })}
                                stashSize={stashSizeDraftV6}
                                onStashSizeUpdate={setStashSizeDraftV6}
                                onCreate={handleCreateMap}
                                onDeleteRequest={requestDeleteMap}
                            />
                        </div>
                        <p className="fws-link-note">
                            The state tables live in standalone fwstate-map objects referenced here by name.
                            Maps can be provisioned from this page — type a new name and use the create
                            button next to the field, existing names appear as suggestions — or via{' '}
                            <code>yanet-cli-fwstatemap</code>. New maps take the service default sizing
                            except for the optional stash size entered beside the create button; a
                            linked map can be replaced but not detached, and it cannot be deleted while a
                            published module config still links it.
                        </p>
                    </div>

                    <div className="fwstate-config-section">
                        <div className="fwstate-config-section__head">
                            <Text variant="subheader-2">{receive ? 'Sync listeners' : 'Sync endpoints'}</Text>
                        </div>
                        <div className="fwstate-sync-grid">
                            {!receive && <>
                            <label className="fwstate-field fwstate-sync-grid__mtu">
                                <Text variant="caption-2" color="secondary">Sync MTU</Text>
                                <TextInput
                                    type="number"
                                    value={current.syncMtu}
                                    onUpdate={(syncMtu) => updateCurrent({ syncMtu })}
                                    error={syncMtuError}
                                    placeholder="1500"
                                    endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">B</Text>}
                                />
                                <span className="yn-field__hint">
                                    Largest sync packet, IPv6+UDP headers included; together with the
                                    mbuf data room it bounds how many state records batch into one packet.
                                    0 selects the default of 1500, empty keeps the stored value. Valid: 0,
                                    or 104..65535.
                                </span>
                            </label>
                            {current.endpoints.map((endpoint, index) => (
                                <div key={index} className="fwstate-sync-grid__endpoint">
                                    <div className="fwstate-field">
                                        <Text variant="caption-2" color="secondary">Endpoint {index + 1}</Text>
                                        <div className="fwstate-endpoint-row">
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Source</Text>
                                                <TextInput value={endpoint.src} onUpdate={(src) => updateEndpoint(index, { src })} error={endpointErrors[index]?.src} placeholder="2001:db8::1" />
                                            </label>
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Destination</Text>
                                                <TextInput value={endpoint.dst} onUpdate={(dst) => updateEndpoint(index, { dst })} error={endpointErrors[index]?.dst} placeholder="ff02::1" />
                                            </label>
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Port</Text>
                                                <TextInput type="number" value={endpoint.port} onUpdate={(port) => updateEndpoint(index, { port })} error={endpointErrors[index]?.port} placeholder="9999" />
                                            </label>
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Delivery</Text>
                                                <Select value={[endpoint.mode]} options={['PIPELINE', 'IN', 'OUT'].map(value => ({ value, content: value }))}
                                                    onUpdate={([mode]) => {
                                                        if (mode === 'PIPELINE' || mode === 'IN' || mode === 'OUT') updateEndpoint(index, { mode });
                                                    }} />
                                            </label>
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Device</Text>
                                                <TextInput disabled={endpoint.mode === 'PIPELINE'} value={endpoint.device} onUpdate={(device) => updateEndpoint(index, { device })} error={endpointErrors[index]?.device} />
                                            </label>
                                            <Button
                                                size="s"
                                                view="outlined"
                                                onClick={() => removeEndpoint(index)}
                                                aria-label={`Remove endpoint ${index + 1}`}
                                            >
                                                <TrashIcon />
                                            </Button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                            <div className="fwstate-sync-grid__endpoint">
                                <Button size="s" view="outlined" onClick={addEndpoint}>
                                    <Icon data={Plus} size={14} /> Add endpoint
                                </Button>
                                <span className="yn-field__hint">
                                    Emitted sync packets are stamped per endpoint and the Ethernet
                                    header is left for the route module to resolve. The list is
                                    unbounded, and an update replaces it whole.
                                </span>
                            </div>
                            </>}
                            {receive && <>
                            {current.listeners.map((listener, index) => (
                                <div key={index} className="fwstate-sync-grid__endpoint">
                                    <div className="fwstate-field">
                                        <Text variant="caption-2" color="secondary">Listener {index + 1}</Text>
                                        <div className="fwstate-endpoint-row">
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Destination</Text>
                                                <TextInput value={listener.dst} onUpdate={(dst) => updateListener(index, { dst })} error={listenerErrors[index]?.dst} placeholder="ff02::1" />
                                            </label>
                                            <label className="fwstate-field">
                                                <Text variant="caption-2" color="secondary">Port</Text>
                                                <TextInput type="number" value={listener.port} onUpdate={(port) => updateListener(index, { port })} error={listenerErrors[index]?.port} placeholder="9999" />
                                            </label>
                                            <Button
                                                size="s"
                                                view="outlined"
                                                onClick={() => removeListener(index)}
                                                aria-label={`Remove listener ${index + 1}`}
                                            >
                                                <TrashIcon />
                                            </Button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                            <div className="fwstate-sync-grid__endpoint">
                                <Button size="s" view="outlined" onClick={addListener}>
                                    <Icon data={Plus} size={14} /> Add listener
                                </Button>
                                <span className="yn-field__hint">
                                    Incoming packets naming a listener by destination and port are
                                    claimed as external sync; emission and reception are
                                    independent. A unicast listener names this router's own address.
                                </span>
                            </div>
                            </>}
                        </div>
                    </div>
                </div>

                <div className="fwstate-config-section">
                    <div className="fwstate-config-section__head">
                        <Text variant="subheader-2">Timeouts</Text>
                    </div>
                    <div className="fwstate-field-grid fwstate-field-grid--timeouts">
                        <label className="fwstate-field">
                            <Text variant="caption-2" color="secondary">TCP SYN+ACK</Text>
                            <TextInput type="number" value={current.tcpSynAck} onUpdate={(tcpSynAck) => updateCurrent({ tcpSynAck })} error={parseDurationToNs(current.tcpSynAck) !== null ? undefined : 'Enter seconds'} endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">s</Text>} />
                        </label>
                        <label className="fwstate-field">
                            <Text variant="caption-2" color="secondary">TCP SYN</Text>
                            <TextInput type="number" value={current.tcpSyn} onUpdate={(tcpSyn) => updateCurrent({ tcpSyn })} error={parseDurationToNs(current.tcpSyn) !== null ? undefined : 'Enter seconds'} endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">s</Text>} />
                        </label>
                        <label className="fwstate-field">
                            <Text variant="caption-2" color="secondary">TCP FIN</Text>
                            <TextInput type="number" value={current.tcpFin} onUpdate={(tcpFin) => updateCurrent({ tcpFin })} error={parseDurationToNs(current.tcpFin) !== null ? undefined : 'Enter seconds'} endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">s</Text>} />
                        </label>
                        <label className="fwstate-field">
                            <Text variant="caption-2" color="secondary">TCP established</Text>
                            <TextInput type="number" value={current.tcp} onUpdate={(tcp) => updateCurrent({ tcp })} error={parseDurationToNs(current.tcp) !== null ? undefined : 'Enter seconds'} endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">s</Text>} />
                        </label>
                        <label className="fwstate-field">
                            <Text variant="caption-2" color="secondary">UDP</Text>
                            <TextInput type="number" value={current.udp} onUpdate={(udp) => updateCurrent({ udp })} error={parseDurationToNs(current.udp) !== null ? undefined : 'Enter seconds'} endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">s</Text>} />
                        </label>
                        <label className="fwstate-field">
                            <Text variant="caption-2" color="secondary">Default</Text>
                            <TextInput type="number" value={current.defaultTimeout} onUpdate={(defaultTimeout) => updateCurrent({ defaultTimeout })} error={parseDurationToNs(current.defaultTimeout) !== null ? undefined : 'Enter seconds'} endContent={<Text className="fwstate-timeout-unit" variant="caption-2" color="secondary">s</Text>} />
                        </label>
                    </div>
                </div>
            </div>
        );
    })();

    const statisticsTab = current && (
        <section className="fws-stats-section">
            {statsFailed && (
                <Label theme="warning">Failed to read state-map statistics</Label>
            )}
            <div className="fws-statcards">
                <div className="fws-statcard">
                    <div className="fws-statcard__lbl">Total states</div>
                    <div className="fws-statcard__val">{fmtCompact(totalStates)}</div>
                    <div className="fws-statcard__meta">{fmtCompact(totalStatesV6)} v6 · {fmtCompact(totalStatesV4)} v4</div>
                </div>
                <div className="fws-statcard">
                    <div className="fws-statcard__lbl">Memory used</div>
                    <div className="fws-statcard__val">
                        {stats ? formatMemoryBytes((stats.ipv4?.memoryUsed() ?? 0n) + (stats.ipv6?.memoryUsed() ?? 0n)) : '—'}
                    </div>
                    <div className="fws-statcard__meta">IPv4 + IPv6 maps</div>
                </div>
                <div className="fws-statcard">
                    <div className="fws-statcard__lbl">Max chain</div>
                    <div className="fws-statcard__val">
                        {stats ? `v4: ${stats.ipv4?.maxChainLength() ?? '—'} · v6: ${stats.ipv6?.maxChainLength() ?? '—'}` : '—'}
                    </div>
                    <div className="fws-statcard__meta">hash collision depth</div>
                </div>
                <div className="fws-statcard">
                    <div className="fws-statcard__lbl">Max deadline</div>
                    <div className="fws-statcard__val fws-statcard__val--mono">
                        {formatNsUtc(stats?.ipv6?.maxDeadline() ?? stats?.ipv4?.maxDeadline())}
                    </div>
                    <div className="fws-statcard__meta">latest state expiry</div>
                </div>
            </div>

            <div className="fwstate-stats-compare">
                <div className="fwstate-stats-compare__head fwstate-stats-compare__head--metric">
                    <span>Metric</span>
                    {statsNote && (
                        <Tooltip content={statsNote} openDelay={0}>
                            <span className="fwstate-stats-compare__note-icon" aria-label={statsNote}>
                                <Icon data={CircleInfo} size={14} />
                            </span>
                        </Tooltip>
                    )}
                </div>
                <div className="fwstate-stats-compare__head">IPv4</div>
                <div className="fwstate-stats-compare__head">IPv6</div>
                {statsRows.map((row) => (
                    <React.Fragment key={row.label}>
                        <div className="fwstate-stats-compare__metric">{row.label}</div>
                        <div className="fwstate-stats-compare__value fwstate-mono">{row.ipv4}</div>
                        <div className="fwstate-stats-compare__value fwstate-mono">{row.ipv6}</div>
                    </React.Fragment>
                ))}
            </div>
        </section>
    );

    return (
        <PageLayout header={pageHeader} className="yn-flat-layout">
            <div className="yn-page yn-flat-page">
                {tabConfigs.length === 0 ? (
                    <EmptyPagePlaceholder
                        message="No FWState configurations found."
                        actionLabel="Add Config"
                        onAction={() => setAddConfigOpen(true)}
                    />
                ) : (
                    <>
                        <div className="fwstate-config-bar">
                            <div className="fwstate-config-bar__tabs">
                                <ConfigTabStrip
                                    configs={tabConfigs}
                                    activeConfig={currentName}
                                    dirtyConfigs={dirtyConfigs}
                                    onSelect={updateActiveConfig}
                                    onAddConfig={() => setAddConfigOpen(true)}
                                    addConfigDisabled={loading}
                                />
                            </div>
                        </div>

                        {loading ? (
                            <PageLoader loading size="l" />
                        ) : (
                        <div className="yn-content fwstate-content">
                            {current && (
                                <div className="fwstate-settings-layout">
                                    <div
                                        className={`fwstate-subtab-panel ${activeSubTab === 'states' ? 'fwstate-subtab-panel--states' : 'fwstate-subtab-panel--scroll'}`}
                                        role="tabpanel"
                                        id="fwstate-subtab-panel"
                                    >
                                        <div className="fwstate-subtab-frame">
                                            <div className="fwstate-subtab-frame__head">
                                                <div className="yn-tabs fwstate-sub-tabs" role="tablist" aria-label="FWState sub tabs">
                                                    {STATE_SUB_TABS.map((tab) => {
                                                        const isActive = tab.id === activeSubTab;
                                                        return (
                                                            <button
                                                                key={tab.id}
                                                                type="button"
                                                                role="tab"
                                                                aria-selected={isActive}
                                                                aria-controls="fwstate-subtab-panel"
                                                                className={`yn-tab${isActive ? ' yn-tab--active' : ''}`}
                                                                onClick={() => updateActiveSubTab(tab.id)}
                                                            >
                                                                <span className="yn-tab__label">{tab.label}</span>
                                                            </button>
                                                        );
                                                    })}
                                                </div>
                                                {subTabHeaderAction && <div className="fwstate-subtab-frame__actions">{subTabHeaderAction}</div>}
                                            </div>
                                        </div>
                                        {activeSubTab === 'configuration' && configurationTab}
                                        {activeSubTab === 'states' && (
                                            <StatesTabBody
                                                key={currentName}
                                                currentName={currentName}
                                                mapName={statesQuery.isIpv6 ? (currentServerMapNames?.v6 ?? '') : (currentServerMapNames?.v4 ?? '')}
                                                statesQuery={statesQuery}
                                                updateStatesQuery={updateStatesQuery}
                                                canLoadStates={canLoadStates}
                                                stats={stats}
                                            />
                                        )}
                                        {activeSubTab === 'statistics' && statisticsTab}
                                    </div>
                                </div>
                            )}
                        </div>
                        )}
                    </>
                )}
            </div>

            <AddConfigModal
                open={addConfigOpen}
                onClose={() => setAddConfigOpen(false)}
                placeholder="e.g. fwstate0"
                existingNames={configNames}
                onCreate={(name) => {
                    setConfigs((prev) => ({ ...prev, [name]: toDraftConfig(null, true) }));
                    setDirtyConfigs((prev) => new Set(prev).add(name));
                    updateActiveConfig(name);
                    setAddConfigOpen(false);
                }}
            />

            <DeleteConfigModal
                open={deleteConfigOpen}
                configName={currentName}
                onClose={() => setDeleteConfigOpen(false)}
                onConfirm={handleDeleteConfig}
            />

            <ConfirmModal
                open={deleteMapTarget !== null}
                title="Delete state map"
                confirmText="Delete"
                busy={mapMutationBusy}
                busyText="Deleting…"
                onClose={() => {
                    if (!mapMutationBusy) {
                        setDeleteMapTarget(null);
                    }
                }}
                onConfirm={() => { void handleDeleteMap(); }}
            >
                <p>Delete the state map <code>{deleteMapTarget?.name}</code>? This cannot be undone.</p>
                <p>Deletion is refused while a published module config still links this map.</p>
            </ConfirmModal>
        </PageLayout>
    );
};

export default FWStatePage;
