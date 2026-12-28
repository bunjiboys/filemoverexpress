import { describe, it, expect, beforeEach } from 'vitest';
import { calls, responses } from '../../../testing/mocks/wails-daemonproxy.mock';
import { openedStreams } from '../../../testing/mocks/wailsio-runtime.mock';
import { DAEMON_STREAM_NAME, wailsDaemonProxy } from './daemon-proxy';

describe('wailsDaemonProxy', () => {
    beforeEach(() => {
        calls.length = 0;
        openedStreams.length = 0;
    });

    it('opens a connection with the Go field names', async () => {
        responses.openConnection = 'conn-1';

        const id = await wailsDaemonProxy.openConnection({bookmarkID: 'b', address: 'http://h:1', psk: 'k'});

        expect(id).toBe('conn-1');
        expect(calls).toEqual([{name: 'OpenConnection', args: [expect.objectContaining({BookmarkID: 'b', Address: 'http://h:1', PSK: 'k'})]}]);
    });

    it('forwards calls to the bindings', async () => {
        responses.call = {Response: 'cmVz', Code: '', Message: ''};

        const result = await wailsDaemonProxy.call('conn-1', '/fme.v1.FmeService/Shutdown', 'cmVx', 5);
        await wailsDaemonProxy.closeConnection('conn-1');

        expect(result.Response).toBe('cmVz');
        expect(calls).toEqual([
            {name: 'Call', args: ['conn-1',
                '/fme.v1.FmeService/Shutdown',
                'cmVx',
                5]}, {name: 'CloseConnection', args: ['conn-1']},
        ]);
    });

    it('opens a new JSON stream on the daemon stream name each time', () => {
        const first = wailsDaemonProxy.openStream();
        const second = wailsDaemonProxy.openStream();

        expect(openedStreams.map((s) => s.name)).toEqual([DAEMON_STREAM_NAME, DAEMON_STREAM_NAME]);
        expect(first).not.toBe(second);
    });
});
