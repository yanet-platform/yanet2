import type { InstanceInfo } from '@yanet/core/api/inspect';

/** Per-module deep-link route. Modules without a dedicated page are absent. */
export const MODULE_ROUTES: Record<string, string> = {
    forward: '/modules/forward',
    route:   '/modules/route',
    decap:   '/modules/decap',
    acl:     '/modules/acl',
    pdump:   '/modules/pdump',
    fwstate: '/modules/fwstate',
    'fwstate-receive': '/modules/fwstate?receive=true',
};

/** Human-readable description for each known dataplane module. */
export const MODULE_DESCRIPTIONS: Record<string, string> = {
    forward: 'Packet forwarding',
    route: 'Routing module',
    decap: 'Packet decapsulation',
    dscp: 'DSCP marking',
    nat64: 'NAT64 translation',
    acl: 'Access control list',
    pdump: 'Packet dump',
    fwstate: 'Local firewall state and sync emission',
    'fwstate-receive': 'Firewall state sync reception',
    'route-mpls': 'MPLS routing',
};

export const normalizeModuleName = (name: string): string => name.toLowerCase();

export const getModuleRoute = (name: string): string | undefined => (
    MODULE_ROUTES[normalizeModuleName(name)]
);

export const getModuleDescription = (name: string): string => (
    MODULE_DESCRIPTIONS[normalizeModuleName(name)] ?? ''
);

export type AgentKind = 'module' | 'system' | 'meta';

/** Aggregated memory and generation metrics for one named agent. */
export interface AgentUsage {
    name: string;
    kind: AgentKind;
    used: bigint;
    limit: bigint;
    free: bigint;
    pct: number;
    gen: bigint;
    instances: number;
}

/** Instance-level memory totals derived from all agent usages. */
export interface MemoryTotals {
    memUsed: bigint;
    memLimit: bigint;
    agents: number;
    agentsActive: number;
    hot: AgentUsage | null;
}

const META_AGENTS = new Set(['function', 'pipeline']);
const MODULE_CARD_MEMORY_ALIASES: Record<string, string[]> = {
    fwstate: ['acl'],
    'fwstate-receive': ['fwstate'],
};

const findAgentUsage = (
    usage: Map<string, AgentUsage>,
    name: string,
): AgentUsage | undefined => {
    const direct = usage.get(name);
    if (direct) {
        return direct;
    }

    const key = normalizeModuleName(name);
    for (const [usageName, agentUsage] of usage) {
        if (normalizeModuleName(usageName) === key) {
            return agentUsage;
        }
    }
    return undefined;
};

/** Return memory usage for a dataplane module card. */
export const getModuleCardAgentUsage = (
    usage: Map<string, AgentUsage>,
    moduleName: string,
): AgentUsage | undefined => {
    const direct = findAgentUsage(usage, moduleName);
    if (direct) {
        return direct;
    }

    const aliases = MODULE_CARD_MEMORY_ALIASES[normalizeModuleName(moduleName)] ?? [];
    for (const alias of aliases) {
        const aliased = findAgentUsage(usage, alias);
        if (aliased) {
            return aliased;
        }
    }
    return undefined;
};

/**
 * Classify and aggregate per-agent memory metrics.
 *
 * Classification priority: meta (function/pipeline) > module (dp_module name
 * match) > system (everything else — plain, vlan, and any future device-type
 * agents regardless of whether devices of that type are present).
 */
export const computeAgentUsage = (instance: InstanceInfo): Map<string, AgentUsage> => {
    const moduleNameByKey = new Map<string, string>();
    for (let idx = 0; idx < instance.dpModulesLength(); idx++) {
        const name = instance.dpModules(idx)!.name();
        if (name) moduleNameByKey.set(normalizeModuleName(name), name);
    }

    const result = new Map<string, AgentUsage>();
    for (let idx = 0; idx < instance.agentsLength(); idx++) {
        const agent = instance.agents(idx)!;
        const name = agent.name() ?? '';
        const moduleName = moduleNameByKey.get(normalizeModuleName(name));
        const resultName = moduleName ?? name;
        let kind: AgentKind;
        if (META_AGENTS.has(name)) {
            kind = 'meta';
        } else if (moduleName) {
            kind = 'module';
        } else {
            kind = 'system';
        }

        const prev = result.get(resultName);
        let limit = 0n;
        let free = 0n;
        let gen = prev?.gen ?? 0n;
        for (let attachment = 0; attachment < agent.instancesLength(); attachment++) {
            const inst = agent.instances(attachment)!;
            limit += inst.memoryLimit();
            free += inst.freeBytes();
            if (inst.generation() > gen) gen = inst.generation();
        }
        const used = (prev?.used ?? 0n) + (limit > free ? limit - free : 0n);
        limit += prev?.limit ?? 0n;
        result.set(resultName, {
            name: resultName,
            kind,
            used,
            limit,
            free: (prev?.free ?? 0n) + free,
            pct: limit > 0n ? Number(used) / Number(limit) : 0,
            gen,
            instances: (prev?.instances ?? 0) + agent.instancesLength(),
        });
    }
    return result;
};

/**
 * Compute instance-level memory totals from a pre-built agent usage map.
 */
export const computeMemoryTotals = (usage: Map<string, AgentUsage>): MemoryTotals => {
    let memUsed = 0n;
    let memLimit = 0n;
    let agents = 0;
    let agentsActive = 0;
    let hot: AgentUsage | null = null;

    for (const u of usage.values()) {
        memUsed += u.used;
        memLimit += u.limit;
        agents += 1;
        if (u.used > 0) {
            agentsActive += 1;
            if (!hot || u.pct > hot.pct) {
                hot = u;
            }
        }
    }
    return { memUsed, memLimit, agents, agentsActive, hot };
};

/** Each pipeline counts once per module, even when several chains reference it. */
export const computeModulePipelineUsage = (instance: InstanceInfo): Map<string, number> => {
    const modulesByFunction = new Map<string, Set<string>>();
    for (let idx = 0; idx < instance.functionsLength(); idx++) {
        const fn = instance.functions(idx)!;
        const types = new Set<string>();
        for (let chainIdx = 0; chainIdx < fn.chainsLength(); chainIdx++) {
            const chain = fn.chains(chainIdx)!;
            for (let moduleIdx = 0; moduleIdx < chain.modulesLength(); moduleIdx++) {
                const type = chain.modules(moduleIdx)!.type();
                if (type) types.add(normalizeModuleName(type));
            }
        }
        modulesByFunction.set(fn.name() ?? '', types);
    }

    const result = new Map<string, number>();
    for (let idx = 0; idx < instance.pipelinesLength(); idx++) {
        const pipeline = instance.pipelines(idx)!;
        const seen = new Set<string>();
        for (let fn = 0; fn < pipeline.functionsLength(); fn++) {
            const types = modulesByFunction.get(pipeline.functions(fn));
            types?.forEach(type => seen.add(type));
        }
        for (const type of seen) result.set(type, (result.get(type) ?? 0) + 1);
    }
    return result;
};
