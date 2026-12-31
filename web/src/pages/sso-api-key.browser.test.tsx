import '@/index.css';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { page, userEvent } from 'vitest/browser';
import { buildSsoKeyRedirect, configureSsoRedirectPolicy, isSsoKeyLoginEnabled } from '@/lib/sso-redirect';
import { SsoAPIKeyPanel, SsoNamedKeys } from './sso-api-key-panel';

const callback = 'https://yt.laisky.com/auth/sso/callback';
const entropy = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA';
const target = new URL(`${callback}?sso_flow=code&sso_client_id=metube&sso_state=${entropy}&sso_challenge=${entropy}&sso_challenge_method=S256`);
const key = 'local-browser-fixture-key';
const generic = 'local-ordinary-sso-fixture';
const secondID = '01941b75-5cf6-70aa-bbc7-e52016d54322';

function configure() {
  configureSsoRedirectPolicy({ ssoRedirect: { legacy_token_redirect: 'allow', clients: [
    { client_id: 'metube', redirect_uris: [callback], api_key_login: true },
    { client_id: 'other', redirect_uris: ['https://other.laisky.com/callback'] },
  ] } });
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  configureSsoRedirectPolicy({ ssoRedirect: { legacy_token_redirect: 'allow', clients: [] } });
  window.localStorage.clear();
  window.sessionStorage.clear();
});

describe('API-key SSO in Chrome', () => {
  it('sends raw key only to opt-in issuer path, strips value on failure and never stores it', async () => {
    await page.viewport(390, 844);
    configure();
    const fetchMock = vi.fn(async () => new Response('{}', { status: 401 }));
    vi.stubGlobal('fetch', fetchMock);
    render(<SsoAPIKeyPanel target={target} usernameSession="" />);
    const field = screen.getByLabelText('API key') as HTMLInputElement;
    await userEvent.fill(field, key);
    await userEvent.click(screen.getByRole('button', { name: 'Sign in with API key' }));
    await waitFor(() => expect(screen.getByRole('status').textContent).toContain('not accepted'));
    expect(field.value).toBe('');
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [path, req] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(path).toBe('/sso/api-key/code');
    expect((req.headers as Record<string, string>).Authorization).toBe(`Bearer ${key}`);
    expect(req.body).not.toContain(key);
    expect(req.referrerPolicy).toBe('no-referrer');
    expect(req.cache).toBe('no-store');
    expect(req.redirect).toBe('error');
    expect(JSON.stringify(window.localStorage)).not.toContain(key);
    expect(JSON.stringify(window.sessionStorage)).not.toContain(key);
  });

  it('returns only code and state to exact registered callback, never key or profile token', async () => {
    configure();
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({ code: entropy, expires_in: 60 }), {headers:{'Content-Type':'application/json'}}));
    vi.stubGlobal('fetch', fetchMock);
    const redirect = new URL(await buildSsoKeyRedirect(target, key));
    expect(redirect.origin + redirect.pathname).toBe(callback);
    expect([...redirect.searchParams.keys()]).toEqual(['sso_code','sso_state']);
    expect(redirect.href).not.toContain(key);
    const wrong = new URL(target.href);
    wrong.searchParams.set('sso_client_id','other');
    expect(isSsoKeyLoginEnabled(wrong)).toBe(false);
    await expect(buildSsoKeyRedirect(wrong,key)).rejects.toThrow();
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('lists masked named keys, disables unavailable keys, selects only verified key ID', async () => {
    await page.viewport(1280,720);
    configure();
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({ keys: [
      {id: '01941b75-5cf6-70aa-bbc7-e52016d54321', name:'Disabled',available:false},
      {id: secondID,name:'Personal',available:true},
    ] })));
    vi.stubGlobal('fetch',fetchMock);
    const selection = vi.fn(async (id: string) => { expect(id).toBe(secondID); });
    render(<SsoNamedKeys token={generic} onSelect={selection} />);
    await userEvent.click(screen.getByRole('button',{name:'Show named API keys'}));
    await waitFor(() => expect(screen.getByRole('button',{name:'Use Personal'})).toBeTruthy());
    expect((screen.getByRole('button',{name:'Use Disabled'}) as HTMLButtonElement).disabled).toBe(true);
    expect(document.body.textContent).not.toContain(secondID);
    await userEvent.click(screen.getByRole('button',{name:'Use Personal'}));
    await waitFor(() => expect(selection).toHaveBeenCalledWith(secondID, expect.any(AbortSignal)));
    expect(document.body.textContent).not.toContain(generic);
  });

  it('stores only owner-scoped alias and preferred token IDs; revoked or other-owner keys never inherit selection', async () => {
    const ownerA = '01941b75-5cf6-70aa-bbc7-e52016d54331';
    const ownerB = '01941b75-5cf6-70aa-bbc7-e52016d54332';
    const otherID = '01941b75-5cf6-70aa-bbc7-e52016d54333';
    let available = true;
    const fetchMock = vi.fn(async (_path: string, request: RequestInit) => {
      const ordinary = (request.headers as Record<string,string>).Authorization === 'Bearer ' + generic;
      return new Response(JSON.stringify(ordinary ? { uid: ownerA, keys: [{ id: secondID, name: 'Personal', available }] } : { uid: ownerB, keys: [{id: otherID, name:'Business', available:true}] }));
    });
    vi.stubGlobal('fetch',fetchMock);
    const result = render(<SsoNamedKeys token={generic} autoLoad />);
    const alias = await screen.findByLabelText('Alias for Personal');
    await userEvent.fill(alias,'Holiday');
    await userEvent.click(screen.getByRole('button',{name:'Save alias'}));
    await userEvent.click(screen.getByRole('button',{name:'Prefer Holiday'}));
    await waitFor(() => expect(screen.getByText(/Preferred API key on this browser/)).toBeTruthy());
    expect(JSON.stringify(window.localStorage)).toContain('Holiday');
    expect(JSON.stringify(window.localStorage)).not.toContain(generic);
    expect(JSON.stringify(window.localStorage)).not.toContain(key);
    expect(document.body.textContent).not.toContain(secondID);
    result.rerender(<SsoNamedKeys token="other-ordinary-fixture" autoLoad />);
    await screen.findByRole('button',{name:'Prefer Business'});
    expect(screen.queryByText('Holiday')).toBeNull();
    result.rerender(<SsoNamedKeys token={generic} autoLoad />);
    await screen.findAllByText('Holiday');
    available = false;
    await userEvent.click(screen.getByRole('button',{name:'Refresh named API keys'}));
    await waitFor(() => expect(screen.queryByText(/Preferred API key on this browser/)).toBeNull());
    expect((screen.getByRole('button',{name:'Prefer Holiday'}) as HTMLButtonElement).disabled).toBe(true);
  });
});
