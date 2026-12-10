// Open in browser, in the built app: the viewer of an HTML artifact has the
// button, the viewer of an image or a markdown artifact does not, and a
// click hands the stored file of the shown version to the system browser.
// The browser is faked: Electron's shell.openExternal records the URL.
// Set SHOTS_DIR to keep screenshots.
import { expect, test, type ElectronApplication, type Page } from '@playwright/test';
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { makeSession } from '../test/fakeDaemon';
import { World } from './world';

const SHOTS = process.env['SHOTS_DIR'];
async function shot(page: Page, name: string) {
  if (!SHOTS) return;
  mkdirSync(SHOTS, { recursive: true });
  for (const theme of ['dark', 'light'] as const) {
    await page.evaluate((t) => (document.documentElement.dataset['theme'] = t), theme);
    await page.waitForTimeout(150);
    await page.screenshot({ path: join(SHOTS, `${name}-${theme}.png`) });
  }
}

// Opening a URL records it instead of starting a browser; with `fail` set
// the opener fails as Electron does when nothing can open the URL.
async function fakeBrowser(app: ElectronApplication) {
  await app.evaluate(({ shell }) => {
    const g = globalThis as unknown as { openedUrls: string[]; openFails: string };
    g.openedUrls = [];
    g.openFails = '';
    shell.openExternal = async (url: string) => {
      if (g.openFails) throw new Error(g.openFails);
      g.openedUrls.push(url);
    };
  });
}
const openedUrls = (app: ElectronApplication) => app.evaluate(() => (globalThis as unknown as { openedUrls: string[] }).openedUrls);

const PNG = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==', 'base64');

test('an HTML artifact opens in the browser from the viewer; other kinds have no button', async () => {
  const w = new World();
  const id = 'landing';
  w.seedTask(id, 'Landing page');
  const file = join(w.home, 'shell', 'state.json');
  const st = JSON.parse(readFileSync(file, 'utf8'));
  st.tasks[0].pipeline = {
    id: 'p', name: 'Landing', createdAt: 1, updatedAt: 1,
    stages: [{ id: 'build', name: 'Build the page', does: '', result: '', substages: false, approval: true }],
  };
  writeFileSync(file, JSON.stringify(st));
  const labels = { 'hopp.project': 'site', 'hopp.task': id, 'hopp.role': 'orchestrator', 'hopp.stage': 'build' };
  w.d.sessions = [makeSession(id, { labels })];
  const now = Math.floor(Date.now() / 1000);
  const artifact = (name: string, version: number, filename: string, mime: string, body: string | Buffer): string => {
    const dir = join(w.home, 'artifacts', id, name, 'v' + version);
    mkdirSync(dir, { recursive: true });
    const path = join(dir, filename);
    writeFileSync(path, body);
    w.d.artifacts.push({
      id: w.d.artifacts.length + 1, scope: id, name, version, filename, mime, size: Buffer.byteLength(body),
      sha256: '', from: id, labels, created_at: now - 100 + w.d.artifacts.length, path,
    });
    return path;
  };
  const html = (v: number) => `<!doctype html><title>Landing</title><h1>Landing v${v}</h1><p>A page wider than its column.</p>`;
  const page1 = artifact('page', 1, 'page.html', 'text/html; charset=utf-8', html(1));
  const page2 = artifact('page', 2, 'page.html', 'text/html; charset=utf-8', html(2));
  artifact('shot', 1, 'shot.png', 'image/png', PNG);
  artifact('notes', 1, 'notes.md', 'text/markdown; charset=utf-8', '# Notes\n');
  w.d.posts.push({ id: 1, from: id, labels: { ...labels, 'hopp.event': 'stage_started' }, attachments: [], created_at: now - 50, body: 'Building the page.' });

  try {
    const page = await w.start();
    await fakeBrowser(w.app!);
    await page.getByText('Landing page').first().click();
    await expect(page.getByTestId('pipeline-task-view')).toBeVisible();

    // The HTML artifact: the button is there, named, and opens version 2.
    await page.getByTestId('artifacts-button').click();
    await page.getByTestId('artifacts-panel').getByTestId('artifact-tile-page@2').click();
    const viewer = page.getByTestId('artifact-viewer');
    await expect(viewer.locator('iframe.viewer-frame')).toBeVisible();
    const open = viewer.getByTestId('open-in-browser');
    await expect(open).toBeVisible();
    await expect(viewer.getByRole('button', { name: 'Open in browser' })).toHaveAttribute('title', 'Open in browser');
    await shot(page, '01-html-viewer');
    await open.click();
    await expect.poll(() => openedUrls(w.app!)).toEqual([pathToFileURL(page2).href]);

    // Comparing: still the selected version on the right, not the other one.
    await viewer.getByRole('button', { name: 'Compare' }).click();
    await expect(viewer.locator('iframe.viewer-frame')).toHaveCount(2);
    await open.click();
    await expect.poll(() => openedUrls(w.app!)).toEqual([pathToFileURL(page2).href, pathToFileURL(page2).href]);
    await viewer.getByRole('button', { name: 'Compare' }).click();

    // The other version, picked in the viewer.
    await viewer.getByTestId('version-picker').click();
    await page.getByRole('menuitemradio', { name: 'Version 1' }).click();
    await open.click();
    await expect.poll(async () => (await openedUrls(w.app!)).at(-1)).toBe(pathToFileURL(page1).href);

    // A failure of the opener shows in the viewer.
    await w.app!.evaluate(() => ((globalThis as unknown as { openFails: string }).openFails = 'No application is set to open the page'));
    await open.click();
    await expect(viewer.getByRole('alert')).toHaveText('No application is set to open the page');
    await shot(page, '02-open-failed');
    expect(await openedUrls(w.app!)).toHaveLength(3);

    // An image and a markdown artifact have no such button.
    await viewer.getByRole('button', { name: 'All artifacts' }).click();
    await page.getByTestId('artifact-tile-shot@1').click();
    await expect(viewer.locator('img.viewer-img')).toBeVisible();
    await expect(viewer.getByTestId('open-in-browser')).toHaveCount(0);
    await viewer.getByRole('button', { name: 'All artifacts' }).click();
    await page.getByTestId('artifact-tile-notes@1').click();
    await expect(viewer.getByTestId('viewer-markdown')).toBeVisible();
    await expect(viewer.getByTestId('open-in-browser')).toHaveCount(0);
    expect(await openedUrls(w.app!)).toHaveLength(3);
  } finally {
    await w.dispose();
  }
});
