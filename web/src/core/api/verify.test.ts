import { Builder, Encoding } from 'flatbuffers';
import { describe, expect, it } from 'vitest';
import { decodeRequest, decodeResponse } from '@yanet/flatbuffers/messages';
import { Node } from '@yanet/flatbuffers/messages/v1/node';
import { Request } from '@yanet/flatbuffers/messages/v1/request';
import { Response } from '@yanet/flatbuffers/messages/v1/response';
import { Total } from '@yanet/flatbuffers/messages/v1/total';
import { ProbeResult } from '@yanet/flatbuffers/messages/v1/probe-result';

const tree = (depth: number) => {
    const builder = new Builder();
    const name = builder.createString('edge');
    let node = Node.createNode(builder, name, 0);
    for (let idx = 1; idx < depth; idx++) {
        node = Node.createNode(builder, name, Node.createChildrenVector(builder, [node]));
    }
    const ports = Request.createPortsVector(builder, [1, 65535]);
    const labels = Request.createLabelsVector(builder, [name, name]);
    builder.finish(Request.createRequest(builder, node, 0, labels, ports));
    return builder.asUint8Array().slice();
};

describe('FlatBuffers verification', () => {
    it('accepts shared strings and recursive tables in an unaligned slice', () => {
        const bytes = tree(4);
        const packet = new Uint8Array(1 + bytes.length);
        packet.set(bytes, 1);
        const result = decodeRequest(packet.subarray(1));
        expect(result.root()?.children(0)?.name()).toBe('edge');
        expect(result.labels(1)).toBe('edge');
        expect(result.portsArray()).toEqual(new Uint16Array([1, 65535]));
    });

    it('rejects vtable lengths the TypeScript accessor would read as negative', () => {
        const bytes = new Uint8Array(0x8000 + 8);
        const view = new DataView(bytes.buffer);
        view.setUint32(0, 0x8000 + 4, true);
        view.setUint16(4, 0x8000, true);
        view.setUint16(6, 4, true);
        view.setInt32(0x8000 + 4, 0x8000, true);
        expect(() => decodeResponse(bytes)).toThrow('Invalid FlatBuffers');
    });

    it('rejects a missing required root', () => {
        const builder = new Builder();
        builder.startObject(0);
        builder.finish(builder.endObject());
        expect(() => decodeRequest(builder.asUint8Array())).toThrow('Invalid FlatBuffers');
    });

    it('rejects a vector extending past the message', () => {
        const data = tree(2);
        const ports = Request.deserialize(data).portsArray()!;
        new DataView(data.buffer).setUint32(ports.byteOffset - 4, 0xffffffff, true);
        expect(() => decodeRequest(data)).toThrow('Invalid FlatBuffers');
    });

    it('rejects an unterminated shared string', () => {
        const bytes = tree(1);
        const name = Request.deserialize(bytes).root()!.name(Encoding.UTF8_BYTES) as Uint8Array;
        bytes[name.byteOffset + name.length] = 1;
        expect(() => decodeRequest(bytes)).toThrow('Invalid FlatBuffers');
    });

    it('limits recursion to 64 tables including the root', () => {
        expect(decodeRequest(tree(63)).root()?.name()).toBe('edge');
        expect(() => decodeRequest(tree(64))).toThrow('Invalid FlatBuffers');
    });

    it('matches the union payload to a known nonzero tag', () => {
        const builder = new Builder();
        const total = Total.createTotal(builder, 52n);
        Response.startResponse(builder);
        Response.addResultType(builder, ProbeResult.Total);
        Response.addResult(builder, total);
        builder.finish(Response.endResponse(builder));
        const bytes = builder.asUint8Array();
        const result = decodeResponse(bytes);
        expect(result.result(new Total()).value()).toBe(52n);
        const tag = result.bb_pos + result.bb!.__offset(result.bb_pos, 4);
        for (const invalid of [0, 255]) {
            bytes[tag] = invalid;
            expect(() => decodeResponse(bytes)).toThrow('Invalid FlatBuffers');
        }
    });
});
