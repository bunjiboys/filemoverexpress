import { describe, it, expect, beforeEach, vi } from 'vitest';
import { create, fromBinary, toBinary } from '@bufbuild/protobuf';
import type { DescMethodStreaming } from '@bufbuild/protobuf';
import { base64Decode, base64Encode } from '@bufbuild/protobuf/wire';
import { Code, ConnectError } from '@connectrpc/connect';
import { createAsyncIterable } from '@connectrpc/connect/protocol';
import { EventType } from '@gen/es/fme/v1/events_pb';
import { FmeService, ListEventsRequestSchema, ListEventsResponseSchema } from '@gen/es/fme/v1/fme_service_pb';
import { ShutdownRequestSchema, ShutdownResponseSchema, ShutdownResult } from '@gen/es/fme/v1/shared_pb';
import { DaemonCallResult, DaemonProxyPort, StreamEventPayload } from '@services/wails/daemon-proxy';
import { codeFromName, WailsTransport } from './wails-transport';

const TARGET = {bookmarkID: 'Local Daemon', address: 'http://127.0.0.1:9999', psk: 'key'};
const SHUTDOWN_RESULT = 1 as ShutdownResult;

/** In-memory DaemonProxyPort: records calls and lets a test push stream events. */
class FakePort implements DaemonProxyPort {
    readonly order: string[] = [];
    readonly listeners = new Map<string, (event: StreamEventPayload) => void>();
    callResult: DaemonCallResult = {Response: '', Code: '', Message: ''};
    startError: Error | null = null;
    openError: Error | null = null;

    openConnection = vi.fn((__spec: { bookmarkID: string; address: string; psk: string }) => {
        this.order.push('open');
        return this.openError ? Promise.reject(this.openError) : Promise.resolve('conn-1');
    });
    closeConnection = vi.fn((__id: string) => Promise.resolve());
    call = vi.fn((__id: string, __method: string, __request: string, __timeoutMs: number) => Promise.resolve(this.callResult));
    startStream = vi.fn((__id: string, __streamID: string, __method: string, __request: string) => {
        this.order.push('start');
        return this.startError ? Promise.reject(this.startError) : Promise.resolve();
    });
    cancelStream = vi.fn((__streamID: string) => Promise.resolve());
    onStreamEvent = vi.fn((streamID: string, callback: (event: StreamEventPayload) => void) => {
        this.order.push('listen');
        this.listeners.set(streamID, callback);
        return () => {
            this.listeners.delete(streamID);
        };
    });

    /** The ID of the stream the transport started most recently. */
    get streamID(): string {
        return this.startStream.mock.calls[this.startStream.mock.calls.length - 1][1];
    }

    emit(event: StreamEventPayload): void {
        this.listeners.get(this.streamID)?.(event);
    }
}

function message(seq: number, type: EventType): StreamEventPayload {
    const bytes = toBinary(ListEventsResponseSchema, create(ListEventsResponseSchema, {eventType: type}));
    return {seq, kind: 'message', data: base64Encode(bytes)};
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

        it('reads the request from connect-es own request iterable', async () => {
            // Clients wrap the request in connect-es's async iterable. The transport reads one item
            // with next() and does not wait on the iterable's return(), which hung in the
            // production build.
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined,
                createAsyncIterable([create(ListEventsRequestSchema, {count: 3})]));
            const collected = collect(res.message);

            port.emit({seq: 1, kind: 'end'});

            expect(await collected).toEqual([]);
            const sent = port.startStream.mock.calls[0][3];
            expect(fromBinary(ListEventsRequestSchema, base64Decode(sent)).count).toBe(3);
        });

        it('rejects a stream call without a request message', async () => {
            const error = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined,
                createAsyncIterable([])).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.InvalidArgument);
            expect(port.startStream).not.toHaveBeenCalled();
        });

        it('registers its listener before it starts the stream', async () => {
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());

            expect(port.order).toEqual(['open',
                'listen',
                'start']);
        });

        it('starts the procedure with a lowercase UUID stream ID', async () => {
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());

            const [id,
                streamID,
                method] = port.startStream.mock.calls[0];
            expect(id).toBe('conn-1');
            expect(streamID).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/);
            expect(method).toBe('/fme.v1.FmeService/ListEvents');
        });

        it('uses a new stream ID for every stream', async () => {
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, once(create(ListEventsRequestSchema)));
            const first = port.streamID;
            await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, once(create(ListEventsRequestSchema)));

            expect(port.streamID).not.toBe(first);
        });

        it('delivers messages in order and ends cleanly', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const collected = collect(res.message);

            port.emit(message(1, 1 as EventType));
            port.emit(message(2, 2 as EventType));
            port.emit({seq: 3, kind: 'end'});

            expect(await collected).toEqual([1, 2]);
            expect(port.listeners.size).toBe(0);
        });

        it('puts events that arrive out of order back in sequence', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const collected = collect(res.message);

            port.emit(message(2, 2 as EventType));
            port.emit({seq: 3, kind: 'end'});
            port.emit(message(1, 1 as EventType));

            expect(await collected).toEqual([1, 2]);
        });

        it('delivers earlier messages and then throws the stream error', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request());
            const seen: EventType[] = [];
            const done = (async () => {
                for await (const item of res.message) {
                    seen.push(item.eventType);
                }
            })().catch((e: unknown) => e);

            port.emit(message(1, 1 as EventType));
            port.emit({seq: 2, kind: 'error', code: 'unauthenticated', message: 'bad key'});
            const error = await done;

            expect(seen).toEqual([1]);
            expect(error).toBeInstanceOf(ConnectError);
            expect((error as ConnectError).code).toBe(Code.Unauthenticated);
            expect((error as ConnectError).rawMessage).toBe('bad key');
        });

        it('cancels the stream on the proxy and throws Canceled when aborted', async () => {
            const controller = new AbortController();
            const res = await transport.stream(FmeService.method.listEvents, controller.signal, undefined, undefined, request());
            const done = collect(res.message).catch((e: unknown) => e);
            const id = port.streamID;

            controller.abort();
            const error = await done;

            expect(port.cancelStream).toHaveBeenCalledWith(id);
            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.listeners.size).toBe(0);
        });

        it('rejects with the proxy error when the stream cannot start', async () => {
            port.startError = new Error('invalid_argument: stream is already running');

            const error = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, request()).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.InvalidArgument);
            expect((error as ConnectError).rawMessage).toBe('stream is already running');
            expect(port.listeners.size).toBe(0);
        });

        it('rejects when already aborted', async () => {
            const controller = new AbortController();
            controller.abort();

            const error = await transport.stream(FmeService.method.listEvents, controller.signal, undefined, undefined, request()).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Canceled);
            expect(port.startStream).not.toHaveBeenCalled();
        });

        it.each(['client_streaming', 'bidi_streaming'] as const)('refuses %s calls as unimplemented', async (kind) => {
            const method = {...FmeService.method.listEvents, methodKind: kind} as unknown as DescMethodStreaming;

            const error = await transport.stream(method, undefined, undefined, undefined, request()).catch((e: unknown) => e);

            expect((error as ConnectError).code).toBe(Code.Unimplemented);
            expect(port.startStream).not.toHaveBeenCalled();
        });
    });

    describe('close', () => {
        it('cancels open streams and releases the connection once', async () => {
            const res = await transport.stream(FmeService.method.listEvents, undefined, undefined, undefined, once(create(ListEventsRequestSchema)));
            const done = collect(res.message).catch((e: unknown) => e);
            const id = port.streamID;

            await transport.close();
            await transport.close();
            const error = await done;

            expect(port.cancelStream).toHaveBeenCalledWith(id);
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
