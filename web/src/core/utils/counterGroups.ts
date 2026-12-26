import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';

const tagValue = (group: fb.CounterGroup, key: string): string => {
    const tag = new fb.CounterTag();
    for (let idx = 0; idx < group.tagsLength(); idx++) {
        group.tags(idx, tag);
        if (tag.key() === key) return tag.value() ?? '';
    }
    return '';
};

export const makeGroupedCounterKey = (tagValues: string[], counterName: string): string =>
    JSON.stringify([...tagValues, counterName]);

export interface GroupedPacketsAndBytes {
    packets: bigint;
    bytes: bigint;
}

/** Sum across workers and repeated groups. Single-value counters carry only packets. */
export const groupCounterPacketsAndBytes = (
    response: fb.CountersByTagsResponse,
    tagKeys: string[],
): Map<string, GroupedPacketsAndBytes> => {
    const result = new Map<string, GroupedPacketsAndBytes>();
    const group = new fb.CounterGroup();
    const counter = new fb.CounterInfo();
    const instance = new fb.CounterInstanceInfo();
    for (let idx = 0; idx < response.groupsLength(); idx++) {
        response.groups(idx, group);
        const tagValues = tagKeys.map(key => tagValue(group, key));
        for (let counterIdx = 0; counterIdx < group.countersLength(); counterIdx++) {
            group.counters(counterIdx, counter);
            const name = counter.name();
            if (!name) continue;

            const key = makeGroupedCounterKey(tagValues, name);
            const totals = result.get(key) ?? { packets: 0n, bytes: 0n };
            for (let worker = 0; worker < counter.instancesLength(); worker++) {
                counter.instances(worker, instance);
                const length = instance.valuesLength();
                if (length > 0) totals.packets += instance.values(0)!;
                if (length > 1) totals.bytes += instance.values(1)!;
            }
            result.set(key, totals);
        }
    }
    return result;
};
