// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FunctionId } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { decodeGetFunctionRequest, decodeListFunctionsResponse, decodeUpdateFunctionRequest } from '@yanet/flatbuffers/function';
import { functionNames, functions } from './functions';

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Function configuration', () => {
    it('distinguishes function names that differ only by a leading U+FEFF', () => {
        const builder = new Builder();
        const names = ['plain', '\uFEFFplain'];
        const ids = names.map(name => FunctionId.createFunctionId(builder, builder.createString(name)));
        const vector = fb.ListFunctionsResponse.createIdsVector(builder, ids);
        builder.finish(fb.ListFunctionsResponse.createListFunctionsResponse(builder, vector));

        expect(functionNames(decodeListFunctionsResponse(builder.asUint8Array()))).toEqual(names);
    });

    it('sends ordered modules and preserves an explicitly disabled chain', async () => {
        const builder = new Builder();
        builder.finish(fb.UpdateFunctionResponse.createUpdateFunctionResponse(builder));
        const headers = { 'Content-Type': 'application/flatbuffers' };
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(builder.asUint8Array().slice(), { headers })));
        await functions.update({
            name: 'edge',
            chains: [
                { chain: { name: 'idle', modules: [] }, weight: 0 },
                {
                    chain: {
                        name: 'live',
                        modules: [{ type: 'acl', name: 'filter' }, { type: 'route', name: 'wan' }],
                    },
                    weight: 65535,
                },
            ],
        });
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/controlplane.ynfb.v1.FunctionService/Update');
        const fn = decodeUpdateFunctionRequest(options?.body as Uint8Array).function_()!;
        expect(fn.id()?.name()).toBe('edge');
        expect(fn.chainsLength()).toBe(2);
        expect(fn.chains(0)?.weight()).toBe(0n);
        expect(fn.chains(1)?.weight()).toBe(65535n);
        const chain = fn.chains(1)?.chain();
        expect(chain?.name()).toBe('live');
        expect(chain?.modules(0)?.type()).toBe('acl');
        expect(chain?.modules(1)?.name()).toBe('wan');
    });

    it('addresses the requested name and rejects a truncated reply', async () => {
        const headers = { 'Content-Type': 'application/flatbuffers' };
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Uint8Array([12, 0, 0, 0]), { headers })));
        await expect(functions.get('edge')).rejects.toThrow('Invalid FlatBuffers');
        const [, options] = vi.mocked(fetch).mock.calls[0];
        expect(decodeGetFunctionRequest(options?.body as Uint8Array).id()?.name()).toBe('edge');
    });
});
