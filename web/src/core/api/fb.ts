import { post, type CallOptions } from './client';

interface Method<T, Streaming extends boolean> {
    readonly path: string;
    readonly streaming: Streaming;
    readonly decode: (data: Uint8Array) => T;
}

const streamType = 'application/x-flatbuffers-stream';
const maxMessageSize = 256 << 20;
const stringDecoder = new TextDecoder('utf-8', { ignoreBOM: true });

/** A leading U+FEFF is part of the field value. */
export const decodeString = (value: string | Uint8Array | null | undefined): string =>
    value instanceof Uint8Array ? stringDecoder.decode(value) : value ?? '';

/** Preserve the gRPC status when a stream fails after its HTTP headers. */
export class StreamError extends Error {
    constructor(readonly code: number, message: string) {
        super(message);
        this.name = 'StreamError';
    }
}

const send = async <T>(method: Method<T, boolean>, request: Uint8Array, options?: CallOptions) => {
    const accept = method.streaming ? streamType : 'application/flatbuffers';
    const bytes = request.buffer instanceof ArrayBuffer
        ? new Uint8Array(request.buffer, request.byteOffset, request.length)
        : request.slice();
    const response = await post(method.path, bytes, accept, options);
    if (response.headers.get('Content-Type') !== accept || !response.body) {
        await response.body?.cancel();
        throw new Error('Expected a binary RPC response');
    }
    return response;
};

/** Send one locally built request and verify its reply before exposing any fields. */
export const call = async <T>(method: Method<T, false>, request: Uint8Array, options?: CallOptions): Promise<T> => {
    const response = await send(method, request, options);
    const bytes = new Uint8Array(await response.arrayBuffer());
    if (bytes.length > maxMessageSize) throw new Error('RPC response too large');
    return method.decode(bytes);
};

/** Pull complete messages on demand. Leaving the loop cancels the HTTP call. */
export async function* stream<T>(
    method: Method<T, true>,
    request: Uint8Array,
    options?: CallOptions,
): AsyncGenerator<T> {
    const response = await send(method, request, options);
    const reader = response.body!.getReader();
    let chunk: Uint8Array = new Uint8Array();

    // A read may split a header, split a message or include several messages.
    const read = async (length: number) => {
        const bytes = new Uint8Array(length);
        let offset = 0;
        while (offset < length) {
            if (chunk.length === 0) {
                const { done, value } = await reader.read();
                if (done) throw new Error('Truncated RPC stream');
                chunk = value;
                continue;
            }
            const count = Math.min(chunk.length, length - offset);
            bytes.set(chunk.subarray(0, count), offset);
            offset += count;
            chunk = chunk.subarray(count);
        }
        return bytes;
    };

    try {
        while (true) {
            // Several replies may have arrived before the caller aborted.
            options?.signal?.throwIfAborted();
            const header = await read(5);
            const length = new DataView(header.buffer).getUint32(1);
            if (length === 0 || length > maxMessageSize || header[0] > 1) {
                throw new Error('Invalid RPC frame');
            }
            const body = await read(length);
            options?.signal?.throwIfAborted();
            if (header[0] === 0) {
                yield method.decode(body);
                continue;
            }
            if (body[0] !== 0) {
                throw new StreamError(body[0], new TextDecoder().decode(body.subarray(1)));
            }
            if (length !== 1 || chunk.length || !(await reader.read()).done) {
                throw new Error('Unexpected data after RPC status');
            }
            return;
        }
    } finally {
        await reader.cancel().catch(() => undefined);
        reader.releaseLock();
    }
}
