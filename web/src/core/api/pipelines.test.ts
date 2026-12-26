// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PipelineId } from '@yanet/flatbuffers/common/commonfb/v1';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { decodeDeletePipelineRequest, decodeGetPipelineRequest, decodeUpdatePipelineRequest } from '@yanet/flatbuffers/pipeline';
import { pipelineNames, pipelines } from './pipelines';

/** Serve one binary response at the HTTP boundary. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Pipeline configuration', () => {
    it('preserves registry order and distinguishes names with a leading U+FEFF', async () => {
        const builder = new Builder();
        const names = ['\uFEFFplain', 'plain'];
        const ids = names.map(name => PipelineId.createPipelineId(builder, builder.createString(name)));
        const vector = fb.ListPipelinesResponse.createIdsVector(builder, ids);
        builder.finish(fb.ListPipelinesResponse.createListPipelinesResponse(builder, vector));
        respond(builder.asUint8Array());
        expect(pipelineNames(await pipelines.list())).toEqual(names);
    });

    it('sends repeated function references in processing order', async () => {
        const builder = new Builder();
        builder.finish(fb.UpdatePipelineResponse.createUpdatePipelineResponse(builder));
        respond(builder.asUint8Array());
        const names = ['route', 'acl', 'route'];
        await pipelines.update({ name: 'main', functions: names.map(name => ({ name })) });
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/controlplane.ynfb.v1.PipelineService/Update');
        const pipeline = decodeUpdatePipelineRequest(options?.body as Uint8Array).pipeline()!;
        expect(pipeline.id()?.name()).toBe('main');
        expect(pipeline.functionsLength()).toBe(names.length);
        expect(names.map((_, idx) => pipeline.functions(idx)?.name())).toEqual(names);
    });

    it('addresses the requested name and rejects a truncated reply', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(pipelines.get('edge')).rejects.toThrow('Invalid FlatBuffers');
        const [, options] = vi.mocked(fetch).mock.calls[0];
        expect(decodeGetPipelineRequest(options?.body as Uint8Array).id()?.name()).toBe('edge');
    });

    it('deletes only the named pipeline', async () => {
        const builder = new Builder();
        builder.finish(fb.DeletePipelineResponse.createDeletePipelineResponse(builder));
        respond(builder.asUint8Array());
        await pipelines.delete('edge');
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/controlplane.ynfb.v1.PipelineService/Delete');
        expect(decodeDeletePipelineRequest(options?.body as Uint8Array).id()?.name()).toBe('edge');
    });
});
