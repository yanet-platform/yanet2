import { Builder, Encoding } from 'flatbuffers';
import { FunctionId, ModuleId } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { FunctionService } from '@yanet/flatbuffers/function';
import type { CallOptions } from './client';
import { call, decodeString } from './fb';

export type { GetFunctionResponse } from '@yanet/flatbuffers/controlplane/ynfb/v1';

/** Editable function configuration shared with the YAML preview. */
export interface FunctionConfig {
    name: string;
    chains: {
        chain: { name: string; modules: { type: string; name: string }[] };
        weight: number;
    }[];
}

export const functionNames = (response: fb.ListFunctionsResponse): string[] =>
    Array.from({ length: response.idsLength() }, (_, idx) =>
        decodeString(response.ids(idx)!.name(Encoding.UTF8_BYTES)));

const functionId = (builder: Builder, name: string) =>
    FunctionId.createFunctionId(builder, builder.createString(name));

export const functions = {
    list: (options?: CallOptions): Promise<fb.ListFunctionsResponse> => {
        const builder = new Builder();
        builder.finish(fb.ListFunctionsRequest.createListFunctionsRequest(builder));
        return call(FunctionService.List, builder.asUint8Array(), options);
    },
    get: (name: string, options?: CallOptions): Promise<fb.GetFunctionResponse> => {
        const builder = new Builder();
        builder.finish(fb.GetFunctionRequest.createGetFunctionRequest(builder, functionId(builder, name)));
        return call(FunctionService.Get, builder.asUint8Array(), options);
    },
    update: ({ name, chains }: FunctionConfig, options?: CallOptions): Promise<fb.UpdateFunctionResponse> => {
        const builder = new Builder();
        const offsets = chains.map(({ chain, weight }) => {
            if (!Number.isSafeInteger(weight) || weight < 0) {
                throw new Error('Chain weight must be a non-negative integer');
            }
            const modules = chain.modules.map(module => ModuleId.createModuleId(
                builder, builder.createString(module.type), builder.createString(module.name),
            ));
            const offset = fb.Chain.createChain(
                builder, builder.createString(chain.name), fb.Chain.createModulesVector(builder, modules),
            );
            return fb.FunctionChain.createFunctionChain(builder, offset, BigInt(weight));
        });
        const definition = fb.Function.createFunction(
            builder, functionId(builder, name), fb.Function.createChainsVector(builder, offsets),
        );
        builder.finish(fb.UpdateFunctionRequest.createUpdateFunctionRequest(builder, definition));
        return call(FunctionService.Update, builder.asUint8Array(), options);
    },
    delete: (name: string, options?: CallOptions): Promise<fb.DeleteFunctionResponse> => {
        const builder = new Builder();
        builder.finish(fb.DeleteFunctionRequest.createDeleteFunctionRequest(builder, functionId(builder, name)));
        return call(FunctionService.Delete, builder.asUint8Array(), options);
    },
};
