import { create, fromBinary, MessageInitShape, toBinary } from '@bufbuild/protobuf';
import type { DescMessage, DescMethodStreaming, DescMethodUnary } from '@bufbuild/protobuf';
import { base64Decode, base64Encode } from '@bufbuild/protobuf/wire';
import { Code, ConnectError } from '@connectrpc/connect';
import type { StreamResponse, Transport, UnaryResponse } from '@connectrpc/connect';
import { DaemonProxyPort, DaemonStreamFrame, DaemonStreamSocket } from '@services/wails/daemon-proxy';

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
 * Each server stream is its own Wails stream: ordered and lossless, and closed with the page. Callbacks
 * that consume it run outside the Angular zone, so callers that touch Angular state re-enter the zone
 * themselves, as they did with the web transport.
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
        throwIfAborted(signal);
        const handle = new StreamHandle(this.port.openStream(), {connectionID, method: procedure(method), request});
        this.openStreams.add(handle);
        handle.onFinished = () => this.openStreams.delete(handle);
        signal?.addEventListener('abort', () => handle.abort(), { once: true });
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

/** Runs one server stream over a Wails stream and exposes its messages as an async iterable. */
class StreamHandle {
    onFinished: (() => void) | null = null;

    private readonly queue: Uint8Array[] = [];
    private waiting: (() => void) | null = null;
    private failure: ConnectError | null = null;
    private ended = false;

    constructor(
        private readonly socket: DaemonStreamSocket,
        request: { connectionID: string; method: string; request: string },
    ) {
        socket.onopen = () => socket.send(request);
        socket.onmessage = (ev) => this.receive(ev.data);
        // Go closes the stream after the last frame. A close without one means the stream was cut
        // off: the app is shutting down or the connection was closed.
        socket.onclose = () => this.finish(new ConnectError('stream closed', Code.Unavailable));
    }

    /** Closes the stream, which cancels it in Go, and ends it locally with a canceled error. */
    abort(): void {
        if (this.ended) {
            return;
        }
        this.finish(new ConnectError('stream canceled', Code.Canceled));
        this.socket.close();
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

    private receive(frame: DaemonStreamFrame): void {
        if (this.ended) {
            return;
        }
        switch (frame.kind) {
            case 'message':
                this.queue.push(base64Decode(frame.data ?? ''));
                this.wake();
                break;
            case 'end':
                this.finish(null);
                break;
            default:
                this.finish(new ConnectError(frame.message ?? 'stream failed', codeFromName(frame.code ?? '')));
        }
    }

    private finish(failure: ConnectError | null): void {
        if (this.ended) {
            return;
        }
        this.failure = failure;
        this.ended = true;
        this.socket.onopen = null;
        this.socket.onmessage = null;
        this.socket.onclose = null;
        this.onFinished?.();
        this.wake();
    }

    private wake(): void {
        const resolve = this.waiting;
        this.waiting = null;
        resolve?.();
    }
}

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

/** Turns an error from a Wails binding (OpenConnection) into a ConnectError. */
function toConnectError(error: unknown): ConnectError {
    return new ConnectError(error instanceof Error ? error.message : String(error), Code.Unavailable);
}
