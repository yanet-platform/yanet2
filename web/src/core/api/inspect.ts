import { Builder, Encoding } from 'flatbuffers';
import { InspectService } from '@yanet/flatbuffers/inspect';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';

export type { DeviceInfo, InstanceInfo } from '@yanet/flatbuffers/controlplane/ynfb/v1';

export const inspect = {
    inspect: (options?: CallOptions): Promise<fb.InspectResponse> => {
        const builder = new Builder();
        builder.finish(fb.InspectRequest.createInspectRequest(builder));
        return call(InspectService.Inspect, builder.asUint8Array(), options);
    },
};

/** Config names of the given module type held in the dataplane's shared-memory inventory.
 *
 * The inventory outlives a module control-plane restart, so it is the only source
 * that still knows a config the service's in-process map lost.
 */
export const inventoryConfigNames = async (moduleType: string): Promise<string[]> => {
    const info = (await inspect.inspect()).instanceInfo();
    const names: string[] = [];
    if (!info) return names;
    for (let idx = 0; idx < info.cpConfigsLength(); idx++) {
        const config = info.cpConfigs(idx)!;
        if (decodeString(config.type(Encoding.UTF8_BYTES)) !== moduleType) continue;
        const name = decodeString(config.name(Encoding.UTF8_BYTES));
        if (name) names.push(name);
    }
    return names;
};

/** Union of a module service's own config names with the shared-memory inventory.
 *
 * Service names come first, in their original order. Inventory-only names are
 * appended in inventory order. Every name appears exactly once, even when
 * `serviceNames` itself contains a duplicate. This ordering guarantees that a
 * config already rendered from the service list never moves or disappears —
 * the inventory can only add names, never reorder or drop existing ones.
 */
export const unionConfigNames = (serviceNames: string[], inventoryNames: string[]): string[] =>
    [...new Set([...serviceNames, ...inventoryNames])];
