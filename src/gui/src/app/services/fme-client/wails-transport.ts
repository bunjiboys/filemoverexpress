import { create, fromBinary, MessageInitShape, toBinary } from '@bufbuild/protobuf';
import type { DescMessage, DescMethodStreaming, DescMethodUnary } from '@bufbuild/protobuf';
import { base64Decode, base64Encode } from '@bufbuild/protobuf/wire';
import { Code, ConnectError } from '@connectrpc/connect';
import type { StreamResponse, Transport, UnaryResponse } from '@connectrpc/connect';
import { DaemonProxyPort, StreamEventPayload } from '@services/wails/daemon-proxy';

/** Where a WailsTransport sends its calls. */
export interface WailsTransportTarget {
    bookmarkID: string;
    address: string;
    psk: string;
}

/**
 * Connect Transport that sends calls through the Go DaemonProxy instead of making HTTP requests from
 * the webview. It supports unary and server-streaming calls; client and bidirectional streaming are
 * unimplemented. The connection to the proxy is opened on first use and released by close().
 *
 * Stream messages arrive as Wails events. Callbacks that consume them run outside the Angular zone,
 * so callers that touch Angular state re-enter the zone themselves, as they did with the web transport.
 */
export class WailsTransport implements Transport {
    private connection: Promise<string> | null = null;
    private readonly openStreams = new Set<StreamHandle>();
    private closed = false;

    constructor(
        private readonly port: DaemonProxyPort,
        private readonly target: WailsTransportTarget,
    ) {}

    async unary<I extends DescMessage, O extends DescMessage>(
        method: DescMethodUnary<I, O>,
        signal: AbortSignal | undefined,
        timeoutMs: number | undefined,
        __header: HeadersInit | undefined,
        input: MessageInitShape<I>,
    ): Promise<UnaryResponse<I, O>> {
        throwIfAborted(signal);
        const connectionID = await this.connect();
        const request = encode(method.input, input);
        const result = await this.port.call(connectionID, procedure(method), request, timeoutMs ?? 0);
        throwIfAborted(signal);
        if (result.Code) {
            throw new ConnectError(result.Message, codeFromName(result.Code));
        }
        return {
            stream: false,
            service: method.parent,
            method,
            header: new Headers(),
            trailer: new Headers(),
            message: fromBinary(method.output, base64Decode(result.Response)),
        };
    }

    async stream<I extends DescMessage, O extends DescMessage>(
        method: DescMethodStreaming<I, O>,
        signal: AbortSignal | undefined,
        __timeoutMs: number | undefined,
        __header: HeadersInit | undefined,
        input: AsyncIterable<MessageInitShape<I>>,
    ): Promise<StreamResponse<I, O>> {
        if (method.methodKind !== 'server_streaming') {
            throw new ConnectError(`${method.methodKind} calls are not supported`, Code.Unimplemented);
        }
        throwIfAborted(signal);
        const request = encode(method.input, await firstOf(input));
        const connectionID = await this.connect();
        const handle = new StreamHandle(this.port, crypto.randomUUID());
        this.openStreams.add(handle);
        handle.onFinished = () => this.openStreams.delete(handle);
        // Listen before starting: events can arrive as soon as the start call has been made.
        handle.listen();
        signal?.addEventListener('abort', () => handle.abort(), { once: true });
        try {
            await this.port.startStream(connectionID, handle.id, procedure(method), request);
        } catch (e) {
            handle.discard();
            throw toConnectError(e);
        }
        if (signal?.aborted) {
            handle.abort();
        }
        return {
            stream: true,
            service: method.parent,
            method,
            header: new Headers(),
            trailer: new Headers(),
            message: handle.messages(method.output),
        };
    }

    /** Ends the streams still open and releases the proxy connection. Safe to call more than once. */
    async close(): Promise<void> {
        if (this.closed) {
            return;
        }
        this.closed = true;
        for (const handle of [...this.openStreams]) {
            handle.abort();
        }
        const pending = this.connection;
        this.connection = null;
        if (pending) {
            try {
                await this.port.closeConnection(await pending);
            } catch (e) {
                console.debug(`Failed to close daemon connection: ${e}`);
            }
        }
    }

    private connect(): Promise<string> {
        if (this.closed) {
            return Promise.reject(new ConnectError('connection closed', Code.Canceled));
        }
        this.connection ??= this.port
            .openConnection({
                bookmarkID: this.target.bookmarkID,
                address: this.target.address,
                psk: this.target.psk,
            })
            .catch((e: unknown) => {
                this.connection = null;
                throw toConnectError(e);
            });
        return this.connection;
    }
}

/** Receives the events of one stream, in order, and exposes them as an async iterable. */
class StreamHandle {
    onFinished: (() => void) | null = null;

    private unlisten: (() => void) | null = null;
    private nextSeq = 1;
    private readonly early = new Map<number, StreamEventPayload>();
    private readonly queue: Uint8Array[] = [];
    private waiting: (() => void) | null = null;
    private failure: ConnectError | null = null;
    private ended = false;

    constructor(
        private readonly port: DaemonProxyPort,
        readonly id: string,
    ) {}

    listen(): void {
        this.unlisten = this.port.onStreamEvent(this.id, (event) => this.receive(event));
    }

    /** Stops listening without telling the proxy; used when the stream never started. */
    discard(): void {
        this.finish(null);
    }

    /** Cancels the stream on the proxy and ends it locally with a canceled error. */
    abort(): void {
        if (this.ended) {
            return;
        }
        this.port.cancelStream(this.id).catch((e: unknown) => console.debug(`Failed to cancel stream: ${e}`));
        this.finish(new ConnectError('stream canceled', Code.Canceled));
    }

    async *messages<O extends DescMessage>(output: O) {
        for (;;) {
            const bytes = this.queue.shift();
            if (bytes) {
                yield fromBinary(output, bytes);
                continue;
            }
            if (this.failure) {
                throw this.failure;
            }
            if (this.ended) {
                return;
            }
            await new Promise<void>((resolve) => {
                this.waiting = resolve;
            });
        }
    }

    private receive(event: StreamEventPayload): void {
        if (this.ended) {
            return;
        }
        this.early.set(event.seq, event);
        for (let next = this.early.get(this.nextSeq); next && !this.ended; next = this.early.get(this.nextSeq)) {
            this.early.delete(this.nextSeq);
            this.nextSeq++;
            this.apply(next);
        }
    }

    private apply(event: StreamEventPayload): void {
        switch (event.kind) {
            case 'message':
                this.queue.push(base64Decode(event.data ?? ''));
                this.wake();
                break;
            case 'end':
                this.finish(null);
                break;
            default:
                this.finish(new ConnectError(event.message ?? 'stream failed', codeFromName(event.code ?? '')));
        }
    }

    private finish(failure: ConnectError | null): void {
        this.failure = failure;
        this.ended = true;
        this.unlisten?.();
        this.unlisten = null;
        this.onFinished?.();
        this.wake();
    }

    private wake(): void {
        const resolve = this.waiting;
        this.waiting = null;
        resolve?.();
    }
}

const CODE_PREFIX = /^([a-z_]+): /;

function procedure(method: DescMethodUnary | DescMethodStreaming): string {
    return `/${method.parent.typeName}/${method.name}`;
}

function encode<I extends DescMessage>(schema: I, input: MessageInitShape<I>): string {
    return base64Encode(toBinary(schema, create(schema, input)));
}

async function firstOf<T>(input: AsyncIterable<T>): Promise<T> {
    // Read one item with next(). Leaving a `for await` loop early awaits the iterator's return(),
    // which never settled for connect-es's request iterable in the production build.
    const first = await input[Symbol.asyncIterator]().next();
    if (first.done) {
        throw new ConnectError('server streaming call needs one request message', Code.InvalidArgument);
    }
    return first.value;
}

function throwIfAborted(signal: AbortSignal | undefined): void {
    if (signal?.aborted) {
        throw new ConnectError('call canceled', Code.Canceled);
    }
}

/** Maps a Connect code name such as `invalid_argument` to its Code. Unknown names become Code.Unknown. */
export function codeFromName(name: string): Code {
    const key = name.split('_').map((part) => part.charAt(0).toUpperCase() + part.slice(1)).join('');
    const code = (Code as unknown as Record<string, Code | string>)[key];
    return typeof code === 'number' ? code : Code.Unknown;
}

/** Turns an error from a Wails binding into a ConnectError; Go errors carry a `<code>: ` prefix. */
function toConnectError(error: unknown): ConnectError {
    if (error instanceof ConnectError) {
        return error;
    }
    const text = error instanceof Error ? error.message : String(error);
    const match = CODE_PREFIX.exec(text);
    if (match) {
        return new ConnectError(text.slice(match[0].length), codeFromName(match[1]));
    }
    return new ConnectError(text, Code.Unavailable);
}
