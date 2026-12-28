import { JSONStream } from '@wailsio/runtime';
import {
    Call,
    CloseConnection,
    OpenConnection,
} from '@wailsApp/daemonproxy';
import { CallResult as BoundCallResult, ConnectionSpec } from '@wailsApp/models';

/** Name of the Wails stream that carries server-streaming RPCs; registered in src/wails/daemonproxy_wails.go. */
export const DAEMON_STREAM_NAME = 'fme-daemon-stream';

/** First frame the page sends on a daemon stream. `request` is base64 protobuf. */
export interface DaemonStreamRequest {
    connectionID: string;
    method: string;
    request: string;
}

/** A frame Go sends on a daemon stream. `end` or `error` is the last one. `data` is base64 protobuf. */
export interface DaemonStreamFrame {
    kind: 'message' | 'end' | 'error';
    data?: string;
    code?: string;
    message?: string;
}

/** The part of a Wails JSON stream the transport uses; it follows the WebSocket interface. */
export interface DaemonStreamSocket {
    onopen: ((ev: Event) => void) | null;
    onmessage: ((ev: MessageEvent<DaemonStreamFrame>) => void) | null;
    onclose: ((ev: CloseEvent) => void) | null;
    send(value: DaemonStreamRequest): void;
    close(): void;
}

/** Outcome of a unary call. `Code` is empty on success, otherwise a Connect code name. */
export type DaemonCallResult = Pick<BoundCallResult, 'Response' | 'Code' | 'Message'>;

/** What the transport needs from the Go DaemonProxy. Bytes cross the boundary as base64. */
export interface DaemonProxyPort {
    openConnection(spec: { bookmarkID: string; address: string; psk: string }): Promise<string>;
    closeConnection(connectionID: string): Promise<void>;
    call(connectionID: string, method: string, requestBase64: string, timeoutMs: number): Promise<DaemonCallResult>;
    /** Opens a new connection to the daemon stream. */
    openStream(): DaemonStreamSocket;
}

/** DaemonProxyPort backed by the generated Wails bindings and a Wails stream. */
export const wailsDaemonProxy: DaemonProxyPort = {
    openConnection: (spec) => OpenConnection(new ConnectionSpec({
        BookmarkID: spec.bookmarkID,
        Address: spec.address,
        PSK: spec.psk,
    })),
    closeConnection: (connectionID) => CloseConnection(connectionID),
    call: (connectionID, method, requestBase64, timeoutMs) => Call(connectionID, method, requestBase64, timeoutMs),
    openStream: () => JSONStream(DAEMON_STREAM_NAME) as unknown as DaemonStreamSocket,
};
