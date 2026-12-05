import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { installConsoleWarming } from './console-warming';

const assets = {
  '/tools/file_io': ['/assets/file-Abcd1234.js', '/assets/shared-Abcd1234.js'],
  '/tools/web_fetch': ['/assets/fetch-Abcd1234.js', '/assets/other-Abcd1234.js'],
  '/tools/memory': ['/assets/memory-Abcd1234.js'],
  '/tools/call_log': ['/query/', '/assets/not-hashed.js'],
  '/debug': ['/assets/inspector-Abcd1234.js'],
  '/sso/profile': ['/assets/profile-Abcd1234.js'],
};
let dispose = () => {};
let fetchAsset: ReturnType<typeof vi.fn>;

function link(path: string, href = path) {
  const anchor = document.createElement('a');
  anchor.href = href;
  anchor.dataset.consoleWarm = path;
  document.body.append(anchor);
  return anchor;
}

function point(anchor: Element, event = 'pointerover', pointerType = 'mouse') {
  anchor.dispatchEvent(new PointerEvent(event, { bubbles: true, pointerType }));
}

async function dwell() {
  await vi.advanceTimersByTimeAsync(151);
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(document, 'readyState', 'get').mockReturnValue('complete');
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
  vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true);
  const hints = document.createElement('script');
  hints.id = 'console-asset-hints';
  hints.type = 'application/json';
  hints.text = JSON.stringify(assets);
  document.body.append(hints);
  fetchAsset = vi.fn(async () => new Response('fixture'));
  vi.stubGlobal('fetch', fetchAsset);
});

afterEach(() => {
  dispose();
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe('console route asset warming', () => {
  it('waits for completed startup and a deliberate mouse dwell', async () => {
    const state = vi.mocked(vi.spyOn(document, 'readyState', 'get')).mockReturnValue('loading');
    dispose = installConsoleWarming(window, '/');
    const anchor = link('/tools/file_io');
    point(anchor);
    await dwell();
    expect(fetchAsset).not.toHaveBeenCalled();

    state.mockReturnValue('complete');
    point(anchor);
    point(anchor, 'pointerout');
    point(anchor, 'pointerover', 'touch');
    await dwell();
    expect(fetchAsset).not.toHaveBeenCalled();

    point(anchor);
    await dwell();
    expect(fetchAsset.mock.calls.map(([url]) => url)).toEqual(assets['/tools/file_io']);
    expect(fetchAsset).toHaveBeenCalledWith(assets['/tools/file_io'][0], {
      credentials: 'same-origin', priority: 'low', redirect: 'error',
    });
  });

  it('warms keyboard focus, but excludes unsupported or non-local destinations', async () => {
    dispose = installConsoleWarming(window, '/console');
    const path = '/tools/file_io';
    const blank = link(path, '/console' + path);
    blank.target = '_blank';
    const download = link(path, '/console' + path);
    download.download = 'fixture';
    const unmarked = link(path, '/console' + path);
    delete unmarked.dataset.consoleWarm;
    for (const anchor of [
      blank, download, unmarked, link(path), link(path, 'https://example.test/console' + path),
      link(path, '/console' + path + '?q=x'), link(path, '/console' + path + '#section'),
      link('/tools/call_log', '/console/tools/call_log'), link('/sso/profile', '/console/sso/profile'),
      link('/debug', '/console/debug'), link('/unknown', '/console/unknown'),
    ]) {
      point(anchor);
      await dwell();
    }
    expect(fetchAsset).not.toHaveBeenCalled();
    const correct = link(path, '/console' + path);
    vi.spyOn(correct, 'matches').mockReturnValue(true);
    correct.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
    await dwell();
    expect(fetchAsset.mock.calls.map(([url]) => url)).toEqual(assets[path]);
  });

  it('deduplicates assets, limits a document to two routes and four requests, and cleans up', async () => {
    dispose = installConsoleWarming(window, '/');
    for (const path of ['/tools/file_io', '/tools/file_io', '/tools/web_fetch', '/tools/memory']) {
      point(link(path));
      await dwell();
    }
    expect(fetchAsset.mock.calls.map(([url]) => url)).toEqual([...assets['/tools/file_io'], ...assets['/tools/web_fetch']]);
    dispose();
    point(link('/tools/file_io'));
    await dwell();
    expect(fetchAsset).toHaveBeenCalledTimes(4);
  });

  it('skips hidden, offline and constrained clients, and swallows an asset failure', async () => {
    dispose = installConsoleWarming(window, '/');
    const anchor = link('/tools/file_io');
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    point(anchor);
    await dwell();
    expect(fetchAsset).not.toHaveBeenCalled();
    visibility.mockReturnValue('visible');

    const online = vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(false);
    point(anchor);
    await dwell();
    expect(fetchAsset).not.toHaveBeenCalled();
    online.mockReturnValue(true);

    const connection = { saveData: true, effectiveType: '4g' };
    Object.defineProperty(navigator, 'connection', { configurable: true, value: connection });
    try {
      point(anchor);
      await dwell();
      connection.saveData = false;
      connection.effectiveType = 'slow-2g';
      point(anchor);
      await dwell();
      expect(fetchAsset).not.toHaveBeenCalled();
    } finally {
      Reflect.deleteProperty(navigator, 'connection');
    }

    fetchAsset.mockRejectedValueOnce(new Error('fixture asset unavailable'));
    point(anchor);
    await dwell();
    expect(fetchAsset).toHaveBeenCalledTimes(1);
  });
});
