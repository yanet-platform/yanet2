export interface CallOptions {
    signal?: AbortSignal;
    compress?: boolean;
    /** Keep related calls on one gateway, including the same-origin gateway (''). */
    baseUrl?: string;
}

/** Error thrown for a non-2xx HTTP response from an API call.
 *
 * Carries the numeric status alongside the formatted message so callers can
 * branch on it (e.g. treating a 404 as a missing config rather than a real
 * failure) instead of parsing the message text.
 */
export class ApiError extends Error {
    readonly status: number;
    readonly statusText: string;
    readonly detail: string;

    constructor(status: number, statusText: string, detail: string) {
        const base = `HTTP ${status} ${statusText}`;
        super(detail ? `${base}: ${detail}` : base);
        this.name = 'ApiError';
        this.status = status;
        this.statusText = statusText;
        this.detail = detail;
    }
}

let apiBase = '';

/** Credentials mode of every API call.
 *
 * A gateway on another origin receives the browser's client certificate
 * only with a credentialed request.
 */
const apiCredentials: RequestCredentials = 'include';

/** Set the default gateway for new calls. An empty string means same-origin. */
export const setApiBase = (base: string): void => {
    apiBase = base;
};

const compressGzip = async (data: BlobPart): Promise<Blob> => {
    const stream = new Blob([data]).stream();
    const compressedStream = stream.pipeThrough(new CompressionStream('gzip'));
    return new Response(compressedStream).blob();
};

/** Extract a human-readable detail from an error response body. */
const readErrorDetail = async (response: Response): Promise<string> => {
    try {
        const text = await response.text();
        if (!text) return '';
        try {
            const parsed = JSON.parse(text);
            if (typeof parsed === 'object' && parsed !== null) {
                if (typeof parsed.message === 'string') return parsed.message;
                if (typeof parsed.error === 'string') return parsed.error;
            }
            return text;
        } catch {
            return text;
        }
    } catch {
        return '';
    }
};

/** Post one message with the gateway credentials, compression and HTTP errors. */
export const post = async (
    servicePath: string,
    body: Uint8Array<ArrayBuffer>,
    accept: string,
    options?: CallOptions,
): Promise<Response> => {
    const url = `${options?.baseUrl ?? apiBase}/api/${servicePath}`;
    const headers: Record<string, string> = {
        'Content-Type': 'application/flatbuffers',
        Accept: accept,
    };

    let requestBody: BodyInit = body;
    if (options?.compress) {
        requestBody = await compressGzip(body);
        headers['Content-Encoding'] = 'gzip';
    }

    const response = await fetch(url, {
        method: 'POST',
        headers,
        body: requestBody,
        signal: options?.signal,
        credentials: apiCredentials,
    });

    if (!response.ok) {
        const detail = await readErrorDetail(response);
        throw new ApiError(response.status, response.statusText, detail);
    }

    return response;
};

export interface LoadKnownConfigsOptions {
    /** Called with the dropped names whenever at least one name was dropped. */
    onDropped?: (names: string[]) => void;
}

/** Marker substituted for a per-name load whose 404 means the config is gone. */
const DROPPED = Symbol('dropped');

/** Load one config per name concurrently, dropping names the backend does not know.
 *
 * The name list and the per-name loader can come from two different
 * registries: the dataplane's shared-memory inventory survives a control-plane
 * restart, while a module service's in-process map is rebuilt empty. Where
 * both come from the same service, a name can still be deleted between the two
 * calls. A 404 therefore means the backend has no such config and it is
 * skipped. Any other failure, including a rejection that is not an ApiError,
 * rejects the whole load as soon as it happens, so a hung or slow sibling
 * request never delays surfacing a real error. The rejection is rethrown
 * unchanged so the caller still sees the original error.
 *
 * A dropped name means its request was a 404, since any other rejection
 * would already have rejected the whole load above. `onDropped` fires
 * whenever at least one name was dropped, passing the dropped names, so a
 * caller can warn about a partial or total loss instead of rendering a
 * silently incomplete or empty state.
 */
export const loadKnownConfigs = async <T>(
    names: string[],
    loadOne: (name: string) => Promise<T>,
    options?: LoadKnownConfigsOptions,
): Promise<T[]> => {
    const results: (T | typeof DROPPED)[] = await Promise.all(names.map((name): Promise<T | typeof DROPPED> =>
        loadOne(name).catch((reason: unknown) => {
            if (reason instanceof ApiError && reason.status === 404) {
                return DROPPED;
            }
            throw reason;
        })
    ));

    const values: T[] = [];
    const dropped: string[] = [];
    results.forEach((result, idx) => {
        if (result === DROPPED) {
            dropped.push(names[idx]);
        } else {
            values.push(result);
        }
    });
    if (dropped.length > 0) {
        options?.onDropped?.(dropped);
    }
    return values;
};

export interface StreamCallbacks<T> {
    onMessage: (data: T) => void;
    onError?: (error: Error) => void;
    onEnd?: () => void;
}
