// @vitest-environment node
import { Builder, Encoding } from 'flatbuffers';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { decodeShowConfigRequest } from '@yanet/flatbuffers/acl';
import * as fb from '@yanet/flatbuffers/modules/acl/controlplane/aclfb/v1';
import { acl } from './acl';
import { encodeUpdate } from './aclWire';
import { decodeString } from './fb';

const respond = (bytes: Uint8Array): void => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(bytes.slice(), {
        headers: { 'Content-Type': 'application/flatbuffers' },
    })));
};

afterEach(() => {
    vi.unstubAllGlobals();
});

describe('ACL configurations', () => {
    it('round-trips BOM-prefixed and space-padded names through a real response buffer', async () => {
        const name = '\uFEFF edge ';
        const bytes = encodeUpdate({
            name,
            fwtable_name_v4: ' four ',
            fwtable_name_v6: '\uFEFFsix ',
            rules: [{ counter: '\uFEFFcounter ', devices: [{ name: '\uFEFFdevice ' }] }],
        });
        respond(bytes);

        const response = await acl.showConfig({ name });
        const [, options] = vi.mocked(fetch).mock.calls[0];
        expect(decodeString(decodeShowConfigRequest(options?.body as Uint8Array).name(Encoding.UTF8_BYTES))).toBe(name);
        expect(response).toMatchObject({
            name,
            fwtable_name_v4: ' four ',
            fwtable_name_v6: '\uFEFFsix ',
        });
        expect(response.rules).toMatchObject([{ counter: '\uFEFFcounter ', devices: [{ name: '\uFEFFdevice ' }] }]);
    });

    it('keeps BOM-prefixed and space-padded configuration names distinct in a real list buffer', async () => {
        const builder = new Builder();
        const names = ['acl', '\uFEFFacl', ' acl '];
        const configs = fb.ListConfigsResponse.createConfigsVector(builder, names.map((name) => builder.createString(name)));
        builder.finish(fb.ListConfigsResponse.createListConfigsResponse(builder, configs));
        respond(builder.asUint8Array());

        await expect(acl.listConfigs()).resolves.toEqual({ configs: names });
    });
});
