// @vitest-environment node
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Builder } from 'flatbuffers';
import { setApiBase } from './client';
import { call, stream } from './fb';
import { Probe } from '@yanet/flatbuffers/messages';
import { Node } from '@yanet/flatbuffers/messages/v1/node';
import { Request } from '@yanet/flatbuffers/messages/v1/request';
import { Response as Reply } from '@yanet/flatbuffers/messages/v1/response';
import { Total } from '@yanet/flatbuffers/messages/v1/total';

const unaryType = 'application/flatbuffers';
const streamType = 'application/x-flatbuffers-stream';

const request = () => {
    const builder = new Builder();
    const root = Node.createNode(builder, builder.createString('edge'), 0);
    builder.finish(Request.createRequest(builder, root, 0, 0, 0));
    return builder.asUint8Array();
};

const reply = (value: bigint) => {
    const builder = new Builder();
    const total = Total.createTotal(builder, value);
    Reply.startResponse(builder);
    Reply.addTotal(builder, total);
    builder.finish(Reply.endResponse(builder));
    return builder.asUint8Array();
};

const dataFrame = (body: Uint8Array) => {
    const frame = new Uint8Array(body.length + 5);
    new DataView(frame.buffer).setUint32(1, body.length);
    frame.set(body, 5);
    return frame;
};

const success = [1, 0, 0, 0, 1, 0];

const respond = (body: BodyInit, contentType = streamType) => {
    const fetch = vi.fn().mockResolvedValue(new Response(body, { headers: { 'Content-Type': contentType } }));
    vi.stubGlobal('fetch', fetch);
    return fetch;
};

afterEach(() => {
    setApiBase('');
    vi.unstubAllGlobals();
});

describe('FlatBuffers RPC', () => {
    it('sends the finished request to the generated path with credentials and reads a 64-bit reply', async () => {
        setApiBase('https://gateway');
        const value = (1n << 60n) + 1n;
        const fetch = respond(reply(value).slice(), unaryType);
        const body = request();
        const signal = new AbortController().signal;
        const result = await call(Probe.Lookup, body, { signal });
        expect(result.total()?.value()).toBe(value);
        expect(fetch).toHaveBeenCalledWith('https://gateway/api/messages.v1.Probe/Lookup', {
            method: 'POST',
            body,
            credentials: 'include',
            headers: { 'Content-Type': unaryType, Accept: unaryType },
            signal,
        });
    });

    it('preserves an HTTP rejection before any response message', async () => {
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response('denied', { status: 403 })));
        await expect(call(Probe.Lookup, request())).rejects.toMatchObject({ status: 403, detail: 'denied' });
    });

    it('rejects a malformed unary reply before returning an accessor', async () => {
        respond(new Uint8Array(8), unaryType);
        await expect(call(Probe.Lookup, request())).rejects.toThrow('Invalid FlatBuffers');
    });

    it('checks each complete message once across split headers, bodies and adjacent frames', async () => {
        const first = dataFrame(reply(11n));
        const second = dataFrame(reply(22n));
        const fetch = respond(new ReadableStream({
            start(controller) {
                controller.enqueue(first.slice(0, 2));
                controller.enqueue(first.slice(2, 8));
                controller.enqueue(new Uint8Array([...first.slice(8), ...second, ...success]));
                controller.close();
            },
        }));
        const decode = vi.fn(Probe.Watch.decode);
        const values = [];
        for await (const response of stream({ ...Probe.Watch, decode }, request())) {
            values.push(response.total()?.value());
        }
        expect(values).toEqual([11n, 22n]);
        expect(decode).toHaveBeenCalledTimes(2);
        expect(fetch).toHaveBeenCalledWith('/api/messages.v1.Probe/Watch', expect.objectContaining({
            credentials: 'include',
            headers: { 'Content-Type': unaryType, Accept: streamType },
        }));
    });

    it('preserves an error after the first reply', async () => {
        respond(new Uint8Array([...dataFrame(reply(42n)), 1, 0, 0, 0, 4, 5, 98, 97, 100]));
        const replies = stream(Probe.Watch, request());
        expect((await replies.next()).value.total().value()).toBe(42n);
        await expect(replies.next()).rejects.toMatchObject({ code: 5, message: 'bad' });
    });

    it.each([
        ['missing status', []],
        ['partial header', [0, 0]],
        ['partial message', [0, 0, 0, 0, 4, 1, 2]],
        ['oversized length', [0, 255, 255, 255, 255]],
        ['unknown kind', [2, 0, 0, 0, 1, 0]],
        ['empty status', [1, 0, 0, 0, 0]],
        ['data after the final status', [...success, 0]],
        ['malformed second message', [...dataFrame(new Uint8Array(12)), ...success]],
    ] as const)('rejects a stream with %s', async (_name, tail) => {
        respond(new Uint8Array([...dataFrame(reply(3n)), ...tail]));
        const replies = stream(Probe.Watch, request());
        expect((await replies.next()).done).toBe(false);
        await expect(replies.next()).rejects.toThrow();
    });

    it('stops before the next buffered message when the caller aborts', async () => {
        const controller = new AbortController();
        respond(new Uint8Array([...dataFrame(reply(1n)), ...dataFrame(reply(2n)), ...success]));
        const replies = stream(Probe.Watch, request(), { signal: controller.signal });
        expect((await replies.next()).done).toBe(false);
        controller.abort();
        await expect(replies.next()).rejects.toMatchObject({ name: 'AbortError' });
    });

    it('cancels the reader when the consumer stops after one message', async () => {
        const cancel = vi.fn();
        respond(new ReadableStream({
            start(controller) { controller.enqueue(dataFrame(reply(1n))); },
            cancel,
        }));
        for await (const result of stream(Probe.Watch, request())) {
            expect(result.total()?.value()).toBe(1n);
            break;
        }
        expect(cancel).toHaveBeenCalledOnce();
    });
});
