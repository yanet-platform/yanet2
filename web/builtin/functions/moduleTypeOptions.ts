import type { InstanceInfo } from '@yanet/core/api/inspect';

export const getAvailableModuleTypesFromInspect = (instance: InstanceInfo): string[] => {
    const types = new Set<string>();
    for (let idx = 0; idx < instance.dpModulesLength(); idx++) {
        const name = instance.dpModules(idx)!.name()?.trim();
        if (name) types.add(name);
    }
    return [...types].sort((a, b) => a.localeCompare(b));
};
