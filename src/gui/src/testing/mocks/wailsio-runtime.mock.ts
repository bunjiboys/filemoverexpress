// Mock for @wailsio/runtime to prevent fetch calls during unit tests

export const Application = {
    Quit: () => Promise.resolve(),
};

export const Clipboard = {
    SetText: (__text: string) => Promise.resolve(),
    Text: () => Promise.resolve(''),
};

// eslint-disable-next-line @typescript-eslint/no-namespace
export namespace Events {
    export class WailsEvent {
        name: string;
        data: unknown;
        sender?: string;

        constructor(name: string, data?: unknown) {
            this.name = name;
            this.data = data ?? null;
        }
    }

    export function Emit(__name: string, __data?: unknown) {
        return Promise.resolve();
    }

    export function On(__eventName: string, __callback: (event: WailsEvent) => void) {
        return () => {
            /* empty */
        };
    }

    export function Once(__eventName: string, __callback: (event: WailsEvent) => void) {
        return () => {
            /* empty */
        };
    }

    export function Off(...__eventNames: string[]) {
        /* empty */
    }

    export function OffAll() {
        /* empty */
    }
}

export const Call = {
    ByID: (...__args: unknown[]) => Promise.resolve(),
    ByName: (...__args: unknown[]) => Promise.resolve(),
};

export type CancellablePromise<T> = Promise<T>;

export const Create = {
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    Array: (__fn: any) => (__arr: any[]) => __arr?.map(__fn) ?? [],
    ByteSlice: (__source: unknown) => (__source ?? ''),
};

/** A JSONStream stand-in. Specs read openedStreams to see which streams were opened and drive them. */
export class FakeJSONSocket {
    onopen: ((ev: Event) => void) | null = null;
    onmessage: ((ev: MessageEvent) => void) | null = null;
    onclose: ((ev: CloseEvent) => void) | null = null;
    readonly sent: unknown[] = [];
    closed = false;

    constructor(readonly name: string) {}

    send(value: unknown): void {
        this.sent.push(value);
    }

    close(): void {
        this.closed = true;
    }
}

export const openedStreams: FakeJSONSocket[] = [];

export function JSONStream(name: string): FakeJSONSocket {
    const socket = new FakeJSONSocket(name);
    openedStreams.push(socket);
    return socket;
}

export function setTransport() {
    /* empty */
}

export function getTransport() {
    return null;
}

export const objectNames = {};
export const clientId = 'test-client';
