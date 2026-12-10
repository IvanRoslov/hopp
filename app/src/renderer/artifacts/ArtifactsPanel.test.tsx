import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Artifact, Result } from '../../shared/shell';
import { fakeBridge } from '../../../test/bridge';
import { ArtifactsPanel } from './ArtifactsPanel';

afterEach(cleanup);
const flush = () =>
  act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });

const art = (id: number, name: string, version: number, filename: string, mime: string): Artifact => ({
  id, scope: 't', name, version, filename, mime, size: 100, sha256: '', from: 'orch', labels: {}, created_at: id,
});

const doc1 = art(1, 'analysis', 1, 'analysis.md', 'text/markdown');
const doc2 = art(2, 'analysis', 2, 'analysis.md', 'text/markdown; charset=utf-8');
const chart = art(3, 'chart', 1, 'chart.png', 'image/png');
const plain = art(4, 'notes', 1, 'notes.txt', 'text/plain');
const page1 = art(5, 'landing', 1, 'landing.html', 'text/html; charset=utf-8');
const page2 = art(6, 'landing', 2, 'landing.html', 'text/html; charset=utf-8');
const texts = { 1: '# Анализ v1\n\n- пункт', 2: '# Анализ v2\n\n| a | b |\n|-|-|\n| 1 | 2 |\n\n![график](./chart.png) [первая версия](analysis@1)', 4: '# not a heading here' };

let opener: ReturnType<typeof vi.fn<(id: number) => Promise<Result<null>>>>;

async function view(viewing: Artifact) {
  const f = fakeBridge({ shell: { state: { projects: [] }, artifactTexts: texts } });
  opener = f.bridge.shell.openArtifactInBrowser as typeof opener;
  const onView = vi.fn();
  render(
    <ArtifactsPanel
      shell={f.bridge.shell}
      pipeline={null}
      artifacts={[doc1, doc2, chart, plain, page1, page2]}
      asks={[]}
      stageFilter=""
      onStageFilter={() => {}}
      viewing={viewing}
      onView={onView}
      onOpenSubmission={() => {}}
    />,
  );
  await flush();
  return onView;
}

describe('the artifact viewer and markdown', () => {
  it('a markdown artifact shows formatted by default; Source shows the raw text', async () => {
    await view(doc2);
    const shown = screen.getByTestId('viewer-markdown');
    expect(shown.querySelector('h1')!.textContent).toBe('Анализ v2');
    expect(shown.querySelector('table')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Rendered' }).getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(screen.getByRole('button', { name: 'Source' }));
    expect(screen.queryByTestId('viewer-markdown')).toBeNull();
    expect(document.querySelector('pre.viewer-text')!.textContent).toContain('# Анализ v2');
  });

  it('images and links naming other artifacts resolve to them', async () => {
    const onView = await view(doc2);
    const shown = screen.getByTestId('viewer-markdown');
    expect(shown.querySelector('img')!.getAttribute('src')).toBe('hopp-artifact://v/3');
    fireEvent.click(within(shown).getByRole('button', { name: 'первая версия' }));
    expect(onView).toHaveBeenCalledWith(doc1);
  });

  it('compare shows both versions formatted, and both as source with the one switch', async () => {
    await view(doc2);
    fireEvent.click(screen.getByRole('button', { name: 'Compare' }));
    await flush();
    expect(screen.getAllByTestId('viewer-markdown').map((m) => m.querySelector('h1')!.textContent)).toEqual(['Анализ v1', 'Анализ v2']);
    fireEvent.click(screen.getByRole('button', { name: 'Source' }));
    expect(screen.queryAllByTestId('viewer-markdown')).toHaveLength(0);
    expect(document.querySelectorAll('pre.viewer-text')).toHaveLength(2);
  });

  it('a plain text artifact has no switch and stays plain', async () => {
    await view(plain);
    expect(screen.queryByRole('button', { name: 'Rendered' })).toBeNull();
    expect(document.querySelector('pre.viewer-text')!.textContent).toBe('# not a heading here');
  });
});

describe('the artifact viewer and the browser', () => {
  it('only an HTML artifact has Open in browser', async () => {
    for (const a of [doc2, chart, plain]) {
      await view(a);
      expect(screen.queryByTestId('open-in-browser')).toBeNull();
      cleanup();
    }
    await view(page2);
    const b = screen.getByRole('button', { name: 'Open in browser' });
    expect(b.getAttribute('data-testid')).toBe('open-in-browser');
    expect(b.getAttribute('title')).toBe('Open in browser');
  });

  it('a click opens the shown version, the selected one while comparing', async () => {
    await view(page2);
    fireEvent.click(screen.getByRole('button', { name: 'Compare' }));
    fireEvent.click(screen.getByTestId('open-in-browser'));
    await flush();
    expect(opener.mock.calls).toEqual([[page2.id]]);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('a failure to open shows in the viewer', async () => {
    await view(page1);
    opener.mockResolvedValueOnce({ ok: false, error: { code: 'internal_error', message: 'artifact file is outside the artifacts folder' } });
    fireEvent.click(screen.getByTestId('open-in-browser'));
    await flush();
    expect(screen.getByRole('alert').textContent).toBe('artifact file is outside the artifacts folder');
    opener.mockRejectedValueOnce(new Error('the main process is gone'));
    fireEvent.click(screen.getByTestId('open-in-browser'));
    await flush();
    expect(screen.getByRole('alert').textContent).toContain('the main process is gone');
    fireEvent.click(screen.getByTestId('open-in-browser'));
    await flush();
    expect(screen.queryByRole('alert')).toBeNull();
  });
});
