import { expect, test } from '@playwright/test';

import { MainScreen } from '../support/app';
import { SEEDED } from '../support/environment';

// The page never calls the daemon. Every call goes through the app's Go process (DaemonProxy),
// which the page reaches over the Wails runtime.
test.describe('daemon transport', () => {
    test('the page makes no request to the daemon API', async ({ page }) => {
        const urls: string[] = [];
        page.on('request', (request) => urls.push(request.url()));

        const app = new MainScreen(page);
        await app.open();
        // A live stream message is what flips the status to Connected, and a listing is a unary call.
        await expect(page.getByText('Connected', { exact: true })).toBeVisible();
        await app.s3.expectEntry(SEEDED.folder);

        expect(urls.filter((url) => url.includes('/fme.v1.FmeService/'))).toEqual([]);
        expect(urls.some((url) => url.includes('/wails/runtime'))).toBe(true);
    });

    test('requests carry no daemon key header', async ({ page }) => {
        const keyed: string[] = [];
        page.on('request', (request) => {
            if ('x-fme-key' in request.headers()) {
                keyed.push(request.url());
            }
        });

        const app = new MainScreen(page);
        await app.open();
        await expect(page.getByText('Connected', { exact: true })).toBeVisible();

        expect(keyed).toEqual([]);
    });
});
