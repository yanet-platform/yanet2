import { Encoding } from 'flatbuffers';
import { decodeString } from '@yanet/core/api/fb';
import type { GetPipelineResponse, PipelineConfig } from '@yanet/core/api/pipelines';
import type { FunctionRef, Pipeline } from './types';

/** Local ids keep repeated references distinct during drag and drop. */
export const apiToLocal = (response: GetPipelineResponse): Pipeline | undefined => {
    const pipeline = response.pipeline();
    if (!pipeline) return undefined;
    const id = decodeString(pipeline.id()?.name(Encoding.UTF8_BYTES));
    const functions: FunctionRef[] = [];
    for (let idx = 0; idx < pipeline.functionsLength(); idx++) {
        const name = decodeString(pipeline.functions(idx)!.name(Encoding.UTF8_BYTES));
        functions.push({ id: `pl:${id}::ref:${idx}::${name}`, name });
    }
    return { id, functions };
};

export const localToApi = (pipeline: Pipeline): PipelineConfig => ({
    name: pipeline.id,
    functions: pipeline.functions.map(({ name }) => ({ name })),
});
