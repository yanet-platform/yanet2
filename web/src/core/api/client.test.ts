// @vitest-environment node
import { afterEach, describe, it, expect, vi } from 'vitest';
import { ApiError, loadKnownConfigs, post, setApiBase } from './client';

afterEach(() => {
    setApiBase('');
    vi.unstubAllGlobals();
});

describe('Gateway selection', () => {
    it('sends a request only to the original gateway when the selection changes during compression', async () => {
        const fetch = vi.fn().mockResolvedValue(new Response());
        vi.stubGlobal('fetch', fetch);
        setApiBase('https://first');
        const response = post('test.Service/Update', Uint8Array.of(1), 'application/flatbuffers', { compress: true });
        setApiBase('https://second');
        await response;

        expect(fetch).toHaveBeenCalledExactlyOnceWith('https://first/api/test.Service/Update', expect.objectContaining({
            headers: expect.objectContaining({ 'Content-Encoding': 'gzip' }),
        }));
    });
});

describe('ApiError', () => {
    it.each([
        [404, 'Not Found'],
        [500, 'Internal Server Error'],
    ] as const)('preserves HTTP status %i on an API error', async (status, statusText) => {
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue({
            ok: false,
            status,
            statusText,
            text: async () => '',
        }));

        const response = post('test.Service/Method', new Uint8Array(), 'application/flatbuffers');
        await expect(response).rejects.toBeInstanceOf(ApiError);
        await expect(response).rejects.toBeInstanceOf(Error);
        await expect(response).rejects.toMatchObject({ status, statusText });
    });
});

describe('loadKnownConfigs', () => {
    it('drops a 404 and keeps the surrounding successes in original order', async () => {
        const loadOne = async (name: string): Promise<string> => {
            if (name === 'b') {
                throw new ApiError(404, 'Not Found', '');
            }
            return `loaded-${name}`;
        };
        const results = await loadKnownConfigs(['a', 'b', 'c'], loadOne);
        expect(results).toEqual(['loaded-a', 'loaded-c']);
    });

    it('rejects with the original error object on a 500', async () => {
        const serverError = new ApiError(500, 'Internal Server Error', '');
        const loadOne = async (name: string): Promise<string> => {
            if (name === 'b') {
                throw serverError;
            }
            return `loaded-${name}`;
        };
        await expect(loadKnownConfigs(['a', 'b', 'c'], loadOne)).rejects.toBe(serverError);
    });

    it('rejects on a rejection that is not an ApiError', async () => {
        const networkError = new TypeError('network failure');
        const loadOne = async (name: string): Promise<string> => {
            if (name === 'a') {
                throw networkError;
            }
            return `loaded-${name}`;
        };
        await expect(loadKnownConfigs(['a', 'b'], loadOne)).rejects.toBe(networkError);
    });

    it('calls onDropped with all names when every name 404s', async () => {
        const loadOne = async (): Promise<string> => {
            throw new ApiError(404, 'Not Found', '');
        };
        const onDropped = vi.fn();
        const results = await loadKnownConfigs(['a', 'b', 'c'], loadOne, { onDropped });
        expect(results).toEqual([]);
        expect(onDropped).toHaveBeenCalledTimes(1);
        expect(onDropped).toHaveBeenCalledWith(['a', 'b', 'c']);
    });

    it('calls onDropped with exactly the dropped name when at least one name succeeds', async () => {
        const loadOne = async (name: string): Promise<string> => {
            if (name === 'b') {
                throw new ApiError(404, 'Not Found', '');
            }
            return `loaded-${name}`;
        };
        const onDropped = vi.fn();
        await loadKnownConfigs(['a', 'b'], loadOne, { onDropped });
        expect(onDropped).toHaveBeenCalledTimes(1);
        expect(onDropped).toHaveBeenCalledWith(['b']);
    });

    it('does not call onDropped when names is empty', async () => {
        const loadOne = async (name: string): Promise<string> => `loaded-${name}`;
        const onDropped = vi.fn();
        await loadKnownConfigs([], loadOne, { onDropped });
        expect(onDropped).not.toHaveBeenCalled();
    });

    it('does not call onDropped when every name loads successfully', async () => {
        const loadOne = async (name: string): Promise<string> => `loaded-${name}`;
        const onDropped = vi.fn();
        const results = await loadKnownConfigs(['a', 'b', 'c'], loadOne, { onDropped });
        expect(results).toEqual(['loaded-a', 'loaded-b', 'loaded-c']);
        expect(onDropped).not.toHaveBeenCalled();
    });

    it('does not call onDropped when a non-404 rejection is rethrown', async () => {
        const serverError = new ApiError(500, 'Internal Server Error', '');
        const loadOne = async (name: string): Promise<string> => {
            if (name === 'a') {
                throw serverError;
            }
            throw new ApiError(404, 'Not Found', '');
        };
        const onDropped = vi.fn();
        await expect(loadKnownConfigs(['a', 'b'], loadOne, { onDropped })).rejects.toBe(serverError);
        expect(onDropped).not.toHaveBeenCalled();
    });

    it('preserves original name order even when a later name settles before an earlier one', async () => {
        const delay = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));
        const loadOne = async (name: string): Promise<string> => {
            if (name === 'a') {
                throw new ApiError(404, 'Not Found', '');
            }
            if (name === 'b') {
                await delay(20);
                return `loaded-${name}`;
            }
            await delay(10);
            return `loaded-${name}`;
        };
        const onDropped = vi.fn();
        const results = await loadKnownConfigs(['a', 'b', 'c'], loadOne, { onDropped });
        expect(results).toEqual(['loaded-b', 'loaded-c']);
        expect(onDropped).toHaveBeenCalledWith(['a']);
    });

    it('rejects as soon as one name fails, without waiting for a sibling that never settles', async () => {
        const serverError = new ApiError(500, 'Internal Server Error', '');
        const loadOne = (name: string): Promise<string> => {
            if (name === 'a') {
                return new Promise<never>((_resolve, reject) => reject(serverError));
            }
            return new Promise<string>(() => {});
        };
        await expect(
            Promise.race([
                loadKnownConfigs(['a', 'b'], loadOne),
                new Promise<never>((_resolve, reject) =>
                    setTimeout(() => reject(new Error('loadKnownConfigs did not settle in time')), 100)
                ),
            ])
        ).rejects.toBe(serverError);
    });
});
