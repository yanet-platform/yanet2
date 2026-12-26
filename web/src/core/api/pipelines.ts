import { Builder, Encoding } from 'flatbuffers';
import { FunctionId, PipelineId } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { PipelineService } from '@yanet/flatbuffers/pipeline';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';

export type { GetPipelineResponse } from '@yanet/flatbuffers/controlplane/ynfb/v1';

/** Editable pipeline configuration shared with the YAML preview. */
export interface PipelineConfig {
    name: string;
    functions: { name: string }[];
}

export const pipelineNames = (response: fb.ListPipelinesResponse): string[] =>
    Array.from({ length: response.idsLength() }, (_, idx) =>
        decodeString(response.ids(idx)!.name(Encoding.UTF8_BYTES)));

const pipelineId = (builder: Builder, name: string) =>
    PipelineId.createPipelineId(builder, builder.createString(name));

export const pipelines = {
    list: (options?: CallOptions): Promise<fb.ListPipelinesResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListPipelinesRequest.createListPipelinesRequest(builder));
        return call(PipelineService.List, builder.asUint8Array(), options);
    },
    get: (name: string, options?: CallOptions): Promise<fb.GetPipelineResponse> => {
        const builder = new Builder();
        builder.finish(fb.GetPipelineRequest.createGetPipelineRequest(builder, pipelineId(builder, name)));
        return call(PipelineService.Get, builder.asUint8Array(), options);
    },
    update: ({ name, functions }: PipelineConfig, options?: CallOptions): Promise<fb.UpdatePipelineResponse> => {
        const builder = new Builder();
        const offsets = functions.map(fn => FunctionId.createFunctionId(builder, builder.createString(fn.name)));
        const definition = fb.Pipeline.createPipeline(
            builder, pipelineId(builder, name), fb.Pipeline.createFunctionsVector(builder, offsets),
        );
        builder.finish(fb.UpdatePipelineRequest.createUpdatePipelineRequest(builder, definition));
        return call(PipelineService.Update, builder.asUint8Array(), options);
    },
    delete: (name: string, options?: CallOptions): Promise<fb.DeletePipelineResponse> => {
        const builder = new Builder();
        builder.finish(fb.DeletePipelineRequest.createDeletePipelineRequest(builder, pipelineId(builder, name)));
        return call(PipelineService.Delete, builder.asUint8Array(), options);
    },
};
