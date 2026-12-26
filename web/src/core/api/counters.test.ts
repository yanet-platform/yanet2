// @vitest-environment node
import { Builder } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { decodeCountersByTagsRequest } from '@yanet/flatbuffers/counters';
import * as fb from '@yanet/flatbuffers/controlplane/ynfb/v1';
import { counters } from './counters';

/** Supply the exact bytes that the client will receive in one HTTP reply. */
const respond = (bytes: Uint8Array): void => {
    const headers = { 'Content-Type': 'application/flatbuffers' };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), { headers })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('Counter queries', () => {
    it('sends binary filters in order and reads an empty group list', async () => {
        const builder = new Builder();
        builder.finish(fb.CountersByTagsResponse.createCountersByTagsResponse(builder, 0));
        respond(builder.asUint8Array());
        const response = await counters.byTags({
            tags: [{ key: 'kind', value: 'runtime' }, { key: 'device', value: '' }],
            query: ['input', 'rx*'],
        });
        const [path, options] = vi.mocked(fetch).mock.calls[0];
        expect(path).toBe('/api/controlplane.ynfb.v1.CountersService/ByTags');
        expect(options?.headers).toMatchObject({ 'Content-Type': 'application/flatbuffers' });
        const request = decodeCountersByTagsRequest(options?.body as Uint8Array);
        expect(request.tagsLength()).toBe(2);
        expect(request.tags(0)?.key()).toBe('kind');
        expect(request.tags(0)?.value()).toBe('runtime');
        expect(request.tags(1)?.key()).toBe('device');
        expect(request.tags(1)?.value()).toBe('');
        expect(request.queryLength()).toBe(2);
        expect(request.query(0)).toBe('input');
        expect(request.query(1)).toBe('rx*');
        expect(response.groupsLength()).toBe(0);
    });

    it('rejects a truncated reply before exposing any counters', async () => {
        respond(new Uint8Array([12, 0, 0, 0]));
        await expect(counters.byTags({})).rejects.toThrow('Invalid FlatBuffers');
    });
});
