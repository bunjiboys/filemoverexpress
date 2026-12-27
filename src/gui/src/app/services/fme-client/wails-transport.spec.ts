import { describe, it, expect, beforeEach, vi } from 'vitest';
import { create, fromBinary, toBinary } from '@bufbuild/protobuf';
import type { DescMethodStreaming } from '@bufbuild/protobuf';
import { base64Decode, base64Encode } from '@bufbuild/protobuf/wire';
import { Code, ConnectError } from '@connectrpc/connect';
import { createAsyncIterable } from '@connectrpc/connect/protocol';
import { EventType } from '@gen/es/fme/v1/events_pb';
import { FmeService, ListEventsRequestSchema, ListEventsResponseSchema } from '@gen/es/fme/v1/fme_service_pb';
import { ShutdownRequestSchema, ShutdownResponseSchema, ShutdownResult } from '@gen/es/fme/v1/shared_pb';
import { DaemonCallResult, DaemonProxyPort, DaemonStreamFrame, DaemonStreamRequest, DaemonStreamSocket } from '@services/wails/daemon-proxy';
import { codeFromName, WailsTransport } from './wails-transport';

const TARGET = {bookmarkID: 'Local Daemon', address: 'http://127.0.0.1:9999', psk: 'key'};
const SHUTDOWN_RESULT = 1 as ShutdownResult;

/** A Wails JSON stream stand-in: the test opens it, pushes frames from "Go" and closes it. */
class FakeSocket implements DaemonStreamSocket {
    onopen: ((ev: Event) => void) | null = null;
    onmessage: ((ev: MessageEvent<DaemonStreamFrame>) => void) | null = null;
    onclose: ((ev: CloseEvent) => void) | null = null;
    readonly sent: DaemonStreamRequest[] = [];
    closed = false;

    send(value: DaemonStreamRequest): void {
        this.sent.push(value);
    }

    close(): void {
        this.closed = true;
    }

    open(): void {
        this.onopen?.(new Event('open'));
    }

    frame(frame: DaemonStreamFrame): void {
        this.onmessage?.({data: frame} as MessageEvent<DaemonStreamFrame>);
    }

    goClose(): void {
        this.onclose?.({} as CloseEvent);
    }
}

/** In-memory DaemonProxyPort: records calls and hands out fake streams. */
class FakePort implements DaemonProxyPort {
    readonly sockets: FakeSocket[] = [];
    callResult: DaemonCallResult = {Response: '', Code: '', Message: ''};
    openError: Error | null = null;

    openConnection = vi.fn((__spec: { bookmarkID: string; address: string; psk: string }) =>
        this.openError ? Promise.reject(this.openError) : Promise.resolve('conn-1'));
    closeConnection = vi.fn((__id: string) => Promise.resolve());
    call = vi.fn((__id: string, __method: string, __request: string, __timeoutMs: number) => Promise.resolve(this.callResult));
    openStream = vi.fn(() => {
        const socket = new FakeSocket();
        this.sockets.push(socket);
        return socket;
    });

    /** The stream the transport opened most recently. */
    get socket(): FakeSocket {
        return this.sockets[this.sockets.length - 1];
    }
}

function message(type: EventType): DaemonStreamFrame {
    const bytes = toBinary(ListEventsResponseSchema, create(ListEventsResponseSchema, {eventType: type}));
    return {kind: 'message', data: base64Encode(bytes)};
}
async function collect(iterable: AsyncIterable<{ eventType: EventType }>): Promise<EventType[]> {
    const out: EventType[] = [];
    for await (const item of iterable) {
        out.push(item.eventType);
    }
    return out;
}

async function* once<T>(value: T): AsyncIterable<T> {
    yield value;
}

describe('WailsTransport', () => {
    let port: FakePort;
    let transport: WailsTransport;

    beforeEach(() => {
        port = new FakePort();
        transport = new WailsTransport(port, TARGET);
    });

    describe('unary', () => {
        beforeEach(() => {
            port.callResult = {
                Response: base64Encode(toBinary(ShutdownResponseSchema, create(ShutdownResponseSchema, {result: SHUTDOWN_RESULT}))),
                Code: '',
                Message: '',
            };
        });

        it('sends the serialized request to the procedure and decodes the response', async () => {
            const res = await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {});

            expect(res.message.result).toBe(SHUTDOWN_RESULT);
            expect(res.stream).toBe(false);
            const [id,
                method,
                request,
                timeoutMs] = port.call.mock.calls[0];
            expect(id).toBe('conn-1');
            expect(method).toBe('/fme.v1.FmeService/Shutdown');
            expect(fromBinary(ShutdownRequestSchema, base64Decode(request))).toEqual(create(ShutdownRequestSchema));
            expect(timeoutMs).toBe(0);
        });

        it('passes the timeout to the proxy', async () => {
            await transport.unary(FmeService.method.shutdown, undefined, 5000, undefined, {});

            expect(port.call.mock.calls[0][3]).toBe(5000);
        });

        it('opens one connection for the bookmark and reuses it', async () => {
            await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {});
            await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {});

            expect(port.openConnection).toHaveBeenCalledTimes(1);
            expect(port.openConnection).toHaveBeenCalledWith(TARGET);
        });

        it('maps the proxy error code to a ConnectError', async () => {
            port.callResult = {Response: '', Code: 'permission_denied', Message: 'nope'};

            const error = await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {}).catch((e: unknown) => e);

            expect(error).toBeInstanceOf(ConnectError);
            expect((error as ConnectError).code).toBe(Code.PermissionDenied);
            expect((error as ConnectError).rawMessage).toBe('nope');
        });

        it('rejects with Canceled and sends nothing when already aborted', async () => {
            const controller = new AbortController();
            controller.abort();

            const error = await transport.unary(FmeService.method.shutdown, controller.signal, undefined, undefined, {}).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.call).not.toHaveBeenCalled();
        });

        it('retries opening the connection after a failure', async () => {
            port.openError = new Error('boom');
            await expect(transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {})).rejects.toBeInstanceOf(ConnectError);

            port.openError = null;
            await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {});

            expect(port.openConnection).toHaveBeenCalledTimes(2);
        });

        it('never makes a request from the webview', async () => {
            const fetchSpy = vi.spyOn(globalThis, 'fetch');

            await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {});

            expect(fetchSpy).not.toHaveBeenCalled();
            fetchSpy.mockRestore();
        });
    });

    describe('server streaming', () => {
        const request = () => once(create(ListEventsRequestSchema));

        it('sends the request frame once the stream is open', async () => {
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined,
                createAsyncIterable([create(ListEventsRequestSchema, {count: 3})]));
            expect(port.socket.sent).toEqual([]);

            port.socket.open();

            expect(port.socket.sent).toHaveLength(1);
            const [sent] = port.socket.sent;
            expect(sent.connectionID).toBe('conn-1');
            expect(sent.method).toBe('/fme.v1.FmeService/ListEvents');
            expect(fromBinary(ListEventsRequestSchema, base64Decode(sent.request)).count).toBe(3);
        });

        it('opens a new stream for every call', async () => {
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());

            expect(port.openStream).toHaveBeenCalledTimes(2);
            expect(port.sockets[0]).not.toBe(port.sockets[1]);
        });

        it('delivers messages in order and ends cleanly', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const collected = collect(res.message);

            port.socket.open();
            port.socket.frame(message(1 as EventType));
            port.socket.frame(message(2 as EventType));
            port.socket.frame({kind: 'end'});
            port.socket.goClose();

            expect(await collected).toEqual([1, 2]);
            expect(res.stream).toBe(true);
        });

        it('delivers earlier messages and then throws the stream error', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const seen: EventType[] = [];
            const done = (async () => {
                for await (const item of res.message) {
                    seen.push(item.eventType);
                }
            })().catch((e: unknown) => e);

            port.socket.frame(message(1 as EventType));
            port.socket.frame({kind: 'error', code: 'unauthenticated', message: 'bad key'});
            const error = await done;

            expect(seen).toEqual([1]);
            expect(error).toBeInstanceOf(ConnectError);
            expect((error as ConnectError).code).toBe(Code.Unauthenticated);
            expect((error as ConnectError).rawMessage).toBe('bad key');
        });

        it('uses defaults for an error frame without code or message', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const done = collect(res.message).catch((e: unknown) => e);

            port.socket.frame({kind: 'error'});

            expect((await done as ConnectError).code).toBe(Code.Unknown);
        });

        it('treats a close without a final frame as unavailable', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const done = collect(res.message).catch((e: unknown) => e);

            port.socket.frame(message(1 as EventType));
            port.socket.goClose();
            const error = await done;

            expect((error as ConnectError).code).toBe(Code.Unavailable);
        });

        it('ignores frames after the stream ended', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const socket = port.socket;
            const onmessage = socket.onmessage;
            socket.frame({kind: 'end'});

            onmessage?.({data: message(5 as EventType)} as MessageEvent<DaemonStreamFrame>);

            expect(await collect(res.message)).toEqual([]);
            expect(socket.onmessage).toBeNull();
        });

        it('closes the stream and throws Canceled when aborted', async () => {
            const controller = new AbortController();
            const res = await transport.stream(FmeService.method.listEvents, controller.signal, undefined, undefined, request());
            const done = collect(res.message).catch((e: unknown) => e);

            controller.abort();
            const error = await done;

            expect(port.socket.closed).toBe(true);
            expect((error as ConnectError).code).toBe(Code.Canceled);
        });

        it('rejects a stream call without a request message', async () => {
            const error = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined,
                createAsyncIterable([])).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.InvalidArgument);
            expect(port.openStream).not.toHaveBeenCalled();
        });

        it('rejects when already aborted', async () => {
            const controller = new AbortController();
            controller.abort();

            const error = await transport.stream(FmeService.method.listEvents, controller.signal, undefined, undefined, request()).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.openStream).not.toHaveBeenCalled();
        });

        it('rejects when aborted while the connection opens', async () => {
            const controller = new AbortController();
            const pending = transport.stream(FmeService.method.listEvents, controller.signal, undefined, undefined, request());
            controller.abort();

            const error = await pending.catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.openStream).not.toHaveBeenCalled();
        });

        it.each(['client_streaming', 'bidi_streaming'] as const)('refuses %s calls as unimplemented', async (kind) => {
            const method = {...FmeService.method.listEvents, methodKind: kind} as unknown as DescMethodStreaming;

            const error = await transport.stream(method, undefined, undefined, undefined, request()).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Unimplemented);
            expect(port.openStream).not.toHaveBeenCalled();
        });
    });
    describe('close', () => {
        it('cancels open streams and releases the connection once', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, once(create(ListEventsRequestSchema)));
            const done = collect(res.message).catch((e: unknown) => e);
            const socket = port.socket;

            await transport.close();
            await transport.close();
            const error = await done;

            expect(socket.closed).toBe(true);
            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.closeConnection).toHaveBeenCalledTimes(1);
            expect(port.closeConnection).toHaveBeenCalledWith('conn-1');
        });

        it('does nothing when no call was ever made', async () => {
            await transport.close();

            expect(port.closeConnection).not.toHaveBeenCalled();
        });

        it('refuses calls after close', async () => {
            await transport.close();

            const error = await transport.unary(FmeService.method.shutdown, undefined, undefined, undefined, {}).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.openConnection).not.toHaveBeenCalled();
        });
    });
});

describe('codeFromName', () => {
    it.each([
        ['canceled', Code.Canceled],
        ['unknown', Code.Unknown],
        ['invalid_argument', Code.InvalidArgument],
        ['deadline_exceeded', Code.DeadlineExceeded],
        ['not_found', Code.NotFound],
        ['permission_denied', Code.PermissionDenied],
        ['failed_precondition', Code.FailedPrecondition],
        ['unimplemented', Code.Unimplemented],
        ['unavailable', Code.Unavailable],
        ['unauthenticated', Code.Unauthenticated],
    ])('maps %s', (name, code) => {
        expect(codeFromName(name)).toBe(code);
    });

    it('maps names it does not know to Unknown', () => {
        expect(codeFromName('')).toBe(Code.Unknown);
        expect(codeFromName('made_up')).toBe(Code.Unknown);
    });
});
