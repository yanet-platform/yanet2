import { useMemo } from 'react';
import type { InstanceInfo } from '@yanet/core/api/inspect';
import {
    computeModulePipelineUsage,
    getModuleDescription,
    normalizeModuleName,
} from './utils';

export interface ModuleCardData {
    key: string;
    name: string;
    cfg: number;
    pipe: number;
    inUse: boolean;
    desc: string;
}

/** Derives the per-module card data array from an instance snapshot. */
export const useModuleCards = (instance: InstanceInfo): ModuleCardData[] => useMemo(() => {
    const pipeUsage = computeModulePipelineUsage(instance);
    const configs = new Map<string, number>();
    for (let idx = 0; idx < instance.cpConfigsLength(); idx++) {
        const key = normalizeModuleName(instance.cpConfigs(idx)!.type() ?? '');
        configs.set(key, (configs.get(key) ?? 0) + 1);
    }

    return Array.from({ length: instance.dpModulesLength() }, (_, idx) => {
        const name = instance.dpModules(idx)!.name() ?? '';
        const key = name || `module-${idx}`;
        const moduleKey = normalizeModuleName(name);
        const cfg = configs.get(moduleKey) ?? 0;
        const pipe = pipeUsage.get(moduleKey) ?? 0;
        const inUse = cfg > 0 || pipe > 0;
        return { key, name, cfg, pipe, inUse, desc: getModuleDescription(name) };
    });
}, [instance]);
