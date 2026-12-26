import { Encoding } from 'flatbuffers';
import { decodeString } from '@yanet/core/api/fb';
import type { FunctionConfig, GetFunctionResponse } from '@yanet/core/api/functions';
import type { Chain, NetworkFunction } from './types';

/** Local ids keep repeated references distinct during drag and drop. */
export const apiToLocal = (response: GetFunctionResponse): NetworkFunction | undefined => {
    const fn = response.function_();
    if (!fn) return undefined;
    const id = decodeString(fn.id()?.name(Encoding.UTF8_BYTES));
    const chains: Chain[] = [];
    let type = '';
    for (let idx = 0; idx < fn.chainsLength(); idx++) {
        const weighted = fn.chains(idx)!;
        const chain = weighted.chain();
        const name = decodeString(chain?.name(Encoding.UTF8_BYTES) ?? `chain${idx}`);
        const modules = [];
        for (let pos = 0; chain && pos < chain.modulesLength(); pos++) {
            const module = chain.modules(pos)!;
            const moduleType = decodeString(module.type(Encoding.UTF8_BYTES));
            const moduleName = decodeString(module.name(Encoding.UTF8_BYTES));
            type ||= moduleType;
            modules.push({
                id: `fn:${id}::ch:${name}::m:${pos}::${moduleType}/${moduleName}`,
                type: moduleType,
                name: moduleName,
            });
        }
        // Published weights are bounded by the 16-bit selection table.
        chains.push({
            id: `fn:${id}::ch:${name}::idx:${idx}`,
            name,
            weight: Number(weighted.weight()),
            modules,
        });
    }
    return { id, type: type || 'forward', chains };
};

export const localToApi = (fn: NetworkFunction): FunctionConfig => ({
    name: fn.id,
    chains: fn.chains.map(({ name, modules, weight }) => ({
        chain: { name, modules: modules.map(({ type, name }) => ({ type, name })) },
        weight,
    })),
});
