// Copying out of the terminal. With tmux's `mouse on` a drag belongs to tmux,
// which hands the copied text to its terminal as OSC 52; the app must put it on
// the clipboard. Option+drag selects in the terminal itself. A real tmux on a
// socket of its own; the clipboard write is replaced, so the human's clipboard
// is not touched.
import { expect, test } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { makeSession } from '../test/fakeDaemon';
import { World } from './world';

test('a mouse selection in tmux reaches the clipboard; Option+drag selects in the app', async () => {
  const w = new World();
  const sock = `hopp-e2e-copy-${process.pid}`;
  w.seedTask('lead', 'Copy the text');
  w.d.sessions = [makeSession('lead', { activity: 'active' })];
  w.d.defaultAttach = ['tmux', '-L', sock, '-f', '/dev/null', 'new-session', '/bin/sh', '-c', 'printf "привет copy world\\n"; exec cat', ';', 'set', '-g', 'mouse', 'on'];
  try {
    const page = await w.start();
    await w.app!.evaluate(({ clipboard }) => {
      const g = globalThis as unknown as { copied: string[] };
      g.copied = [];
      clipboard.writeText = async (t: string) => void g.copied.push(t);
    });
    const copied = () => w.app!.evaluate(() => (globalThis as unknown as { copied: string[] }).copied);

    await page.getByTestId('task-row').filter({ hasText: 'Copy the text' }).click();
    await expect(page.locator('.xterm-rows')).toContainText('привет copy world', { timeout: 15_000 });
    await expect(page.locator('.xterm.enable-mouse-events')).toBeVisible();

    const row = (await page.locator('.xterm-rows > div').first().boundingBox())!;
    const cols = await page.evaluate(() => {
      const s = document.querySelector('.xterm-rows > div > span')!;
      return s.getBoundingClientRect().width / s.textContent!.length;
    });
    const y = row.y + row.height / 2;
    const drag = async () => {
      await page.mouse.move(row.x + cols * 0.3, y);
      await page.mouse.down();
      await page.mouse.move(row.x + cols * 5, y, { steps: 4 });
      await page.mouse.move(row.x + cols * 10.7, y, { steps: 4 });
      await page.mouse.up();
    };

    await drag();
    await expect.poll(copied).toEqual(['привет copy']);

    // Option+drag: tmux sees nothing, the selection is the app's own and the
    // page's copy event (Cmd+C) carries it.
    await page.keyboard.down('Alt');
    await drag();
    await page.keyboard.up('Alt');
    const text = await page.evaluate(() => {
      const data = new DataTransfer();
      document.querySelector('.xterm-helper-textarea')!.dispatchEvent(new ClipboardEvent('copy', { clipboardData: data, bubbles: true, cancelable: true }));
      return data.getData('text/plain');
    });
    expect(text).toBe('привет copy');
    expect(await copied()).toHaveLength(1);
  } finally {
    await w.dispose();
    try {
      execFileSync('tmux', ['-L', sock, 'kill-server'], { stdio: 'ignore' });
    } catch {
      // no server left
    }
  }
});
