import { Builder } from 'flatbuffers';
import { CountersService } from '@yanet/flatbuffers/counters';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import type { CallOptions } from './client';
import { call } from './fb';

export interface CounterTag {
    key: string;
    value: string;
}

interface CounterFilters {
    tags?: readonly CounterTag[];
    query?: readonly string[];
}

export const counters = {
    byTags: ({ tags = [], query = [] }: CounterFilters, options?: CallOptions): Promise<fb.CountersByTagsResponse> => {
        const builder = new Builder();
        const predicates = tags.map(({ key, value }) =>
            fb.CounterTag.createCounterTag(builder, builder.createString(key), builder.createString(value)),
        );
        const patterns = query.map(pattern => builder.createString(pattern));
        const request = fb.CountersByTagsRequest;
        builder.finish(request.createCountersByTagsRequest(
            builder, request.createTagsVector(builder, predicates), request.createQueryVector(builder, patterns),
        ));
        return call(CountersService.ByTags, builder.asUint8Array(), options);
    },
};
