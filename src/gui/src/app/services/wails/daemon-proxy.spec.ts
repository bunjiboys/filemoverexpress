import { describe, it, expect, vi, afterEach } from 'vitest';
import { Events } from '@wailsio/runtime';
import { Call, CancelStream, CloseConnection, OpenConnection, StartStream } from '@wailsApp/daemonproxy';
import { STREAM_EVENT_PREFIX, StreamEventPayload, wailsDaemonProxy } from './daemon-proxy';

describe('wailsDaemonProxy', () => {
    afterEach(() => {
        vi.clearAllMocks();
    });

    it('opens a connection with the Go field names', async () => {
        vi.mocked(OpenConnection).mockResolvedValueOnce('conn-1');

        const id = await wailsDaemonProxy.openConnection({bookmarkID: 'b', address: 'http://h:1', psk: 'k'});

        expect(id).toBe('conn-1');
        expect(OpenConnection).toHaveBeenCalledWith(expect.objectContaining({BookmarkID: 'b', Address: 'http://h:1', PSK: 'k'}));
    });

    it('forwards calls and streams to the bindings', async () => {
        vi.mocked(Call).mockResolvedValueOnce({Response: 'cmVz', Code: '', Message: ''});

        const result = await wailsDaemonProxy.call('conn-1', '/fme.v1.FmeService/Shutdown', 'cmVx', 5);
        await wailsDaemonProxy.startStream('conn-1', 'stream-1', '/fme.v1.FmeService/ListEvents', 'cmVx');
        await wailsDaemonProxy.cancelStream('stream-1');
        await wailsDaemonProxy.closeConnection('conn-1');

        expect(result.Response).toBe('cmVz');
        expect(Call).toHaveBeenCalledWith('conn-1', '/fme.v1.FmeService/Shutdown', 'cmVx', 5);
        expect(StartStream).toHaveBeenCalledWith('conn-1', 'stream-1', '/fme.v1.FmeService/ListEvents', 'cmVx');
        expect(CancelStream).toHaveBeenCalledWith('stream-1');
        expect(CloseConnection).toHaveBeenCalledWith('conn-1');
    });

    it('listens on the stream event name and hands over the payload', () => {
        const off = vi.fn();
        const on = vi.spyOn(Events, 'On').mockReturnValue(off);
        const callback = vi.fn();

        const unlisten = wailsDaemonProxy.onStreamEvent('stream-1', callback);

        expect(on).toHaveBeenCalledWith(`${STREAM_EVENT_PREFIX}stream-1`, expect.any(Function));
        const payload: StreamEventPayload = {seq: 1, kind: 'end'};
        (on.mock.calls[0][1] as (event: { data: unknown }) => void)({data: payload});
        expect(callback).toHaveBeenCalledWith(payload);
        expect(unlisten).toBe(off);
        on.mockRestore();
    });
});