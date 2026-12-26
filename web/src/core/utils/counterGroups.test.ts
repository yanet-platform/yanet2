import { Builder } from 'flatbuffers';
import { describe, expect, it } from 'vitest';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { groupCounterPacketsAndBytes, makeGroupedCounterKey } from './counterGroups';

/** Build one counter with a value vector per worker. */
const counter = (builder: Builder, name: string, ...workers: bigint[][]) => {
    const instances = workers.map(values => fb.CounterInstanceInfo.createCounterInstanceInfo(
        builder, fb.CounterInstanceInfo.createValuesVector(builder, values),
    ));
    return fb.CounterInfo.createCounterInfo(
        builder, builder.createString(name), fb.CounterInfo.createInstancesVector(builder, instances),
    );
};

/** Group the given counters under one device. */
const group = (builder: Builder, device: string, ...counters: number[]) => {
    const tag = fb.CounterTag.createCounterTag(builder, builder.createString('device'), builder.createString(device));
    return fb.CounterGroup.createCounterGroup(
        builder, fb.CounterGroup.createTagsVector(builder, [tag]), fb.CounterGroup.createCountersVector(builder, counters),
    );
};

/** Return a local response in the supplied group order. */
const response = (builder: Builder, ...groups: number[]) => {
    const vector = fb.CountersByTagsResponse.createGroupsVector(builder, groups);
    builder.finish(fb.CountersByTagsResponse.createCountersByTagsResponse(builder, vector));
    return fb.CountersByTagsResponse.deserialize(builder.asUint8Array());
};

describe('Counter totals by tag and name', () => {
    it('sums full-width packet and byte values across workers and separates names and devices', () => {
        const builder = new Builder();
        const max = (1n << 64n) - 1n;
        const reply = response(builder,
            group(builder, 'eth0', counter(builder, 'rx', [max, 1000n], [5n, max])),
            group(builder, 'eth0', counter(builder, 'tx', [3n, 300n])),
            group(builder, 'eth1', counter(builder, 'rx', [7n, 700n])),
        );
        const grouped = groupCounterPacketsAndBytes(reply, ['device']);
        expect(grouped.get(makeGroupedCounterKey(['eth0'], 'rx'))).toEqual({ packets: max + 5n, bytes: max + 1000n });
        expect(grouped.get(makeGroupedCounterKey(['eth0'], 'tx'))).toEqual({ packets: 3n, bytes: 300n });
        expect(grouped.get(makeGroupedCounterKey(['eth1'], 'rx'))).toEqual({ packets: 7n, bytes: 700n });
    });

    it('merges duplicate names and groups without reading missing byte counts or tags', () => {
        const builder = new Builder();
        const reply = response(builder,
            group(builder, 'eth0', counter(builder, 'input', [10n]), counter(builder, 'input', [5n])),
            group(builder, 'eth0', counter(builder, 'input', [7n], [])),
            group(builder, 'eth1', counter(builder, 'input', [100n])),
        );
        const grouped = groupCounterPacketsAndBytes(reply, ['device', 'pipeline']);
        expect(grouped.get(makeGroupedCounterKey(['eth0', ''], 'input'))).toEqual({ packets: 22n, bytes: 0n });
        expect(grouped.get(makeGroupedCounterKey(['eth1', ''], 'input'))).toEqual({ packets: 100n, bytes: 0n });
    });
});
