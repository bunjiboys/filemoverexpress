import { Events } from '@wailsio/runtime';
import {
    Call,
    CancelStream,
    CloseConnection,
    OpenConnection,
    StartStream,
} from '@wailsApp/daemonproxy';
import { CallResult as BoundCallResult, ConnectionSpec } from '@wailsApp/models';

/** Name prefix of the Wails events that carry a stream's messages; the stream ID follows it. */
export const STREAM_EVENT_PREFIX = 'fme:stream:';

/** Payload of a stream event, as emitted by the Go DaemonProxy. `data` is base64 protobuf. */
export interface StreamEventPayload {
    seq: number;
    kind: 'message' | 'end' | 'error';
    data?: string;
    code?: string;
    message?: string;
}

/** Outcome of a unary call. `Code` is empty on success, otherwise a Connect code name. */
export type DaemonCallResult = Pick<BoundCallResult, 'Response' | 'Code' | 'Message'>;

/** What the transport needs from the Go DaemonProxy. Bytes cross the boundary as base64. */
export interface DaemonProxyPort {
    openConnection(spec: { bookmarkID: string; address: string; psk: string }): Promise<string>;
    closeConnection(connectionID: string): Promise<void>;
    call(connectionID: string, method: string, requestBase64: string, timeoutMs: number): Promise<DaemonCallResult>;
    startStream(connectionID: string, streamID: string, method: string, requestBase64: string): Promise<void>;
    cancelStream(streamID: string): Promise<void>;
    /** Registers a listener for a stream's events and returns a function that removes it. */
    onStreamEvent(streamID: string, callback: (event: StreamEventPayload) => void): () => void;
}

/** DaemonProxyPort backed by the generated Wails bindings and the Wails event bus. */
export const wailsDaemonProxy: DaemonProxyPort = {
    openConnection: (spec) => OpenConnection(new ConnectionSpec({
        BookmarkID: spec.bookmarkID,
        Address: spec.address,
        PSK: spec.psk,
    })),
    closeConnection: (connectionID) => CloseConnection(connectionID),
    call: (connectionID, method, requestBase64, timeoutMs) => Call(connectionID, method, requestBase64, timeoutMs),
    startStream: (connectionID, streamID, method, requestBase64) => StartStream(connectionID, streamID, method, requestBase64),
    cancelStream: (streamID) => CancelStream(streamID),
    onStreamEvent: (streamID, callback) => Events.On(STREAM_EVENT_PREFIX + streamID, (event) => {
        callback(event.data as StreamEventPayload);
    }),
};
