import { describe, expect, it } from 'vitest';
import { Builder } from 'flatbuffers';
import { DPModuleInfo, InstanceInfo } from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { getAvailableModuleTypesFromInspect } from './moduleTypeOptions';

const instance = (...names: (string | null)[]) => {
    const builder = new Builder();
    const modules = InstanceInfo.createDpModulesVector(builder, names.map((name) =>
        DPModuleInfo.createDPModuleInfo(builder, name === null ? 0 : builder.createString(name))));
    InstanceInfo.startInstanceInfo(builder);
    InstanceInfo.addDpModules(builder, modules);
    builder.finish(InstanceInfo.endInstanceInfo(builder));
    return InstanceInfo.deserialize(builder.asUint8Array());
};

describe('Available dataplane modules', () => {
    it('trims, de-duplicates, and sorts module types from inspect', () => {
        const data = instance(' route ', 'acl', 'fwstate', 'acl', '  ', null);
        expect(getAvailableModuleTypesFromInspect(data)).toEqual(['acl', 'fwstate', 'route']);
    });

    it('returns an empty list when inspect provides no usable module names', () => {
        expect(getAvailableModuleTypesFromInspect(instance(' ', null))).toEqual([]);
    });
});
