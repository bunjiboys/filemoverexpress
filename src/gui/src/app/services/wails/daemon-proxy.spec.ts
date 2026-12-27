import { describe, it, expect, vi, beforeEach } from 'vitest';
import { Events } from '@wailsio/runtime';
import { calls, responses } from '../../../testing/mocks/wails-daemonproxy.mock';
import { STREAM_EVENT_PREFIX, StreamEventPayload, wailsDaemonProxy } from './daemon-proxy';

describe('wailsDaemonProxy', () => {
    beforeEach(() => {
        calls.length = 0;
    });

    it('opens a connection with the Go field names', async () => {
        responses.openConnection = 'conn-1';

        const id = await wailsDaemonProxy.openConnection({bookmarkID: 'b', address: 'http://h:1', psk: 'k'});

        expect(id).toBe('conn-1');
        expect(calls).toEqual([{name: 'OpenConnection', args: [expect.objectContaining({BookmarkID: 'b', Address: 'http://h:1', PSK: 'k'})]}]);
    });

    it('forwards calls and streams to the bindings', async () => {
        responses.call = {Response: 'cmVz', Code: '', Message: ''};

        const result = await wailsDaemonProxy.call('conn-1', '/fme.v1.FmeService/Shutdown', 'cmVx', 5);
        await wailsDaemonProxy.startStream('conn-1', 'stream-1', '/fme.v1.FmeService/ListEvents', 'cmVx');
        await wailsDaemonProxy.cancelStream('stream-1');
        await wailsDaemonProxy.closeConnection('conn-1');

        expect(result.Response).toBe('cmVz');
        expect(calls).toEqual([
            {name: 'Call', args: ['conn-1',
                '/fme.v1.FmeService/Shutdown',
                'cmVx',
                5]},
            {name: 'StartStream', args: ['conn-1',
                'stream-1',
                '/fme.v1.FmeService/ListEvents',
                'cmVx']},
            {name: 'CancelStream', args: ['stream-1']},
            {name: 'CloseConnection', args: ['conn-1']},
        ]);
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