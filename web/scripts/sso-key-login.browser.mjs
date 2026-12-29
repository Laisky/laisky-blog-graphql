// Local browser-entry acceptance with synthetic issuer responses and callback.
// No production endpoint or credential is contacted: intercept every non-local
// browser request and allow only the exact synthetic callback.
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { createServer } from 'vite';

const callback = 'https://yt.laisky.com/auth/sso/callback';
const entropy = Buffer.alloc(32, 7).toString('base64url');
const state = Buffer.alloc(32, 8).toString('base64url');
const challenge = Buffer.alloc(32, 9).toString('base64url');
const syntheticKey = 'local-browser-key-fixture';
const genericSession = 'local-username-session-fixture';
const namedKey = '01941b75-5cf6-70aa-bbc7-e52016d54322';
const urlFor = (client, redirect) => `${redirect}?sso_flow=code&sso_client_id=${client}&sso_state=${state}&sso_challenge=${challenge}&sso_challenge_method=S256`;

const vite = await createServer({ server: { host: '127.0.0.1', port: 0, strictPort: true } });
let browser;
try {
  await vite.listen();
  const address = vite.httpServer.address();
  assert.equal(typeof address, 'object');
  const origin = `http://127.0.0.1:${address.port}`;
  browser = await chromium.launch({ channel: process.env.VITEST_BROWSER_CHANNEL || 'chrome' });
  const runtimeConfig = {
    site: { router: 'sso' }, publicApiBasePath: '',
    ssoRedirect: { legacy_token_redirect: 'deny', clients: [
      { client_id: 'metube', redirect_uris: [callback], api_key_login: true },
      { client_id: 'other', redirect_uris: ['https://other.laisky.com/callback'] },
    ] },
  };
  for (const scenario of ['raw', 'selected', 'legacy']) {
    const context = await browser.newContext({ viewport: scenario === 'raw' ? { width: 390, height: 844 } : { width: 1280, height: 720 } });
    const calls = [];
    try {
      if (scenario === 'selected') await context.addInitScript(({origin,token}) => {
        if (location.origin === origin) localStorage.setItem('laisky_sso_token',token);
      },{origin,token:genericSession});
      await context.route('**/*', async (route) => {
        const req = route.request();
        const u = new URL(req.url());
        if (u.origin === origin) {
          if (u.pathname === '/runtime-config.json') return route.fulfill({ json: runtimeConfig });
          if (u.pathname === '/sso/api-key/list') {
            calls.push('list');
            assert.equal(req.headers().authorization,`Bearer ${genericSession}`);
            return route.fulfill({ json: { keys: [{ id:namedKey,name:'Personal',available:true }] } });
          }
          if (u.pathname === '/sso/api-key/code' || u.pathname === '/sso/api-key/select') {
            const selecting = u.pathname.endsWith('/select');
            calls.push(selecting ? 'select' : 'proof');
            assert.equal(req.method(),'POST');
            assert.equal(req.headers().authorization,`Bearer ${selecting ? genericSession : syntheticKey}`);
            const body = req.postDataJSON();
            assert.deepEqual(body, { client_id:'metube',redirect_uri:callback,state,code_challenge:challenge,code_challenge_method:'S256', ...(selecting ? { token_id:namedKey } : {}) });
            assert(!req.postData().includes(syntheticKey));
            return route.fulfill({ json: { code:entropy,expires_in:60 } });
          }
          // Prevent any accidentally proxied app requests from reaching the default backend.
          if (u.pathname === '/query' || u.pathname === '/graphql' || u.pathname.startsWith('/mcp') || u.pathname.startsWith('/sso/') || u.pathname.startsWith('/tools/') || u.pathname.startsWith('/ui') || u.pathname === '/health' || u.pathname === '/status') return route.abort();
          return route.continue();
        }
        if (u.origin + u.pathname === callback) {
          calls.push('callback');
          assert.deepEqual([...u.searchParams.entries()],[['sso_code',entropy],['sso_state',state]]);
          assert(!u.href.includes(syntheticKey));
          assert(!u.href.includes(genericSession));
          assert(!req.headers().referer || !req.headers().referer.includes(syntheticKey));
          return route.fulfill({ contentType:'text/html',body:'<html><body>synthetic callback complete</body></html>' });
        }
        return route.abort();
      });
      const page = await context.newPage();
      const localTarget = new URL(origin);
      localTarget.searchParams.set('redirect_to', scenario === 'legacy' ? urlFor('other','https://other.laisky.com/callback') : urlFor('metube',callback));
      if (scenario === 'selected') localTarget.searchParams.set('key_login','1');
      await page.goto(localTarget.href);
      await page.getByLabel('Account ID').waitFor();
      if (scenario === 'legacy') {
        assert.equal(await page.getByRole('button',{name:'Sign in with API key'}).count(),0);
        assert.deepEqual(calls,[]);
        continue;
      }
      if (scenario === 'raw') {
        await page.getByLabel('API key',{exact:true}).fill(syntheticKey);
        await page.getByRole('button',{name:'Sign in with API key'}).click();
      } else {
        await page.getByRole('button',{name:'Show named API keys'}).click();
        await page.getByRole('button',{name:'Use Personal'}).click();
      }
      await page.waitForURL(`${callback}?**`);
      assert.equal(await page.locator('body').innerText(),'synthetic callback complete');
      assert.deepEqual(calls,scenario === 'raw' ? ['proof','callback'] : ['list','select','callback']);
      assert(!JSON.stringify(await context.storageState()).includes(syntheticKey));
    } finally { await context.close(); }
  }
  console.log('Native Chrome issuer entry: raw key, named-key selection and unchanged legacy form passed (3/3).');
} finally {
  await browser?.close();
  await vite.close();
}
