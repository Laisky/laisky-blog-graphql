// Real production-bundle regression for an initial CSS preload failure.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { join, resolve } from 'node:path';
import { chromium } from 'playwright';

const root = resolve('dist');
const server = createServer(async (req, res) => {
  const path = new URL(req.url, 'http://localhost').pathname;
  if (path === '/runtime-config.json') {
    res.setHeader('Content-Type', 'application/json');
    res.end('{}');
    return;
  }
  const file = path === '/' ? 'index.html' : path.slice(1);
  if (file.includes('..')) { res.writeHead(404); res.end(); return; }
  try {
    const bytes = await readFile(join(root, file));
    res.setHeader('Content-Type', file.endsWith('.js') ? 'text/javascript' : file.endsWith('.css') ? 'text/css' : 'text/html');
    res.end(bytes);
  } catch { res.writeHead(404); res.end(); }
});
await new Promise(resolveReady => server.listen(0, '127.0.0.1', resolveReady));
const origin = 'http://127.0.0.1:' + server.address().port;
let browser;
try {
  browser = await chromium.launch({ channel: process.env.VITEST_BROWSER_CHANNEL || 'chrome' });
  for (const mode of ['transient', 'persistent']) {
    const page = await browser.newPage();
    let documents = 0; let failures = 0;
    await page.route('**/*', async route => {
      const u = new URL(route.request().url());
      if (u.origin !== origin) return route.abort();
      if (u.pathname === '/' && route.request().isNavigationRequest()) documents++;
      if (/^\/assets\/bootstrap-[\w-]+\.css$/.test(u.pathname) && (mode === 'persistent' || failures === 0)) {
        failures++;
        return route.abort('failed');
      }
      await route.continue();
    });
    await page.goto(origin + '/?fixture=retained#preserved');
    if (mode === 'transient') {
      try {
        const appRoot = page.locator('#root');
        await appRoot.getByRole('heading', { name: 'Available Tools', exact: true }).waitFor({ timeout: 10_000 });
        await appRoot.getByRole('link', { name: 'Open Inspector', exact: true }).waitFor({ timeout: 10_000 });
        assert.equal(await page.locator('#agent-readable-summary').count(), 0, 'static fallback gives way to the working console');
        assert.equal(await appRoot.getByRole('button', { name: 'Reload page' }).count(), 0);
        assert.equal(await appRoot.getByRole('heading', { name: 'Page not found', exact: true }).count(), 0);
        assert.equal(await appRoot.getByRole('heading', { name: 'This page could not be loaded', exact: true }).count(), 0);
      } catch (error) {
        assert.ok(failures > 0, 'actual bootstrap CSS failure was injected');
        console.error('bootstrap failed to recover: documents=%d, CSS failures=%d', documents, failures);
        throw error;
      }
      assert.equal(documents, 2, 'one reload should restore the working application');
    } else {
      await page.getByRole('button', { name: 'Reload page' }).waitFor({ timeout: 10_000 });
      assert.equal(documents, 2, 'persistent failure uses only one automatic reload');
      assert.equal(failures, 2);
      assert.equal(await page.getByRole('alert').count(), 1);
      assert.equal(await page.locator('#agent-readable-summary').count(), 1, 'keep useful static page visible');
      // The user can still retry explicitly after the automatic budget is exhausted.
      await Promise.all([
        page.waitForEvent('framenavigated', { predicate: frame => frame === page.mainFrame() }),
        page.getByRole('button', { name: 'Reload page' }).click(),
      ]);
      await page.getByRole('button', { name: 'Reload page' }).waitFor({ timeout: 10_000 });
      assert.equal(documents, 3, 'manual retry does not reset the automatic reload guard');
      assert.equal(failures, 3);
    }
    assert.equal(page.url(), origin + '/?fixture=retained#preserved');
    assert.ok(failures > 0, 'intercepted the actual emitted bootstrap CSS');
    console.log('%s: %d document visits, %d actual CSS failures, URL retained', mode, documents, failures);
    await page.close();
  }
} finally {
  await browser?.close();
  await new Promise(resolveClose => server.close(resolveClose));
}
