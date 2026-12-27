// Mock for generated Wails bindings (@wailsApp/daemonproxy). The functions are spies so specs can assert on them.
import { vi } from 'vitest';

export const OpenConnection = vi.fn((__spec: unknown) => Promise.resolve('connection-1'));
export const CloseConnection = vi.fn((__connectionID: string) => Promise.resolve());
export const Call = vi.fn((__connectionID: string, __method: string, __request: string, __timeoutMs: number) =>
    Promise.resolve({Response: '', Code: '', Message: ''}));
export const StartStream = vi.fn((__connectionID: string, __streamID: string, __method: string, __request: string) => Promise.resolve());
export const CancelStream = vi.fn((__streamID: string) => Promise.resolve());
