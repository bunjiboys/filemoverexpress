// Mock for generated Wails bindings (@wailsApp/daemonproxy). It records each call in `calls` and
// answers with `responses`, so specs can check what was sent without importing vitest here: a
// vitest import in an app-reachable mock breaks vi.mock in other specs.

export const calls: { name: string; args: unknown[] }[] = [];

export const responses = {
    openConnection: 'connection-1',
    call: {Response: '', Code: '', Message: ''},
};

function record(name: string, args: unknown[]): void {
    calls.push({name, args});
}

export const OpenConnection = (...args: unknown[]) => {
    record('OpenConnection', args);
    return Promise.resolve(responses.openConnection);
};
export const CloseConnection = (...args: unknown[]) => {
    record('CloseConnection', args);
    return Promise.resolve();
};
export const Call = (...args: unknown[]) => {
    record('Call', args);
    return Promise.resolve(responses.call);
};
export const StartStream = (...args: unknown[]) => {
    record('StartStream', args);
    return Promise.resolve();
};
export const CancelStream = (...args: unknown[]) => {
    record('CancelStream', args);
    return Promise.resolve();
};