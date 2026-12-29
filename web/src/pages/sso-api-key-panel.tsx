import { useRef, useState } from 'react';
import { KeyRound } from 'lucide-react';

import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { publicApiPath } from '@/lib/api-base';
import { buildSsoKeyRedirect, buildSsoRedirectUrl } from '@/lib/sso-redirect';

interface NamedKey {
  id: string;
  name: string;
  available: boolean;
}

async function listKeys(token: string): Promise<NamedKey[]> {
  const response = await fetch(publicApiPath('/sso/api-key/list'), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
    body: '{}',
    cache: 'no-store', credentials: 'omit', redirect: 'error', referrerPolicy: 'no-referrer',
    signal: AbortSignal.timeout(10_000),
  });
  if (!response.ok) throw new Error('Unable to list named API keys.');
  const raw = await response.text();
  if (raw.length > 256_000) throw new Error('Invalid API key list.');
  const data: unknown = JSON.parse(raw);
  if (!data || typeof data !== 'object' || !('keys' in data) || !Array.isArray(data.keys) || data.keys.length > 1000) {
    throw new Error('Invalid API key list.');
  }
  return data.keys.map((key: unknown) => {
    if (!key || typeof key !== 'object' || !('id' in key) || typeof key.id !== 'string' ||
        !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(key.id) ||
        !('name' in key) || typeof key.name !== 'string' || key.name.length > 128 ||
        !('available' in key) || typeof key.available !== 'boolean') throw new Error('Invalid API key list.');
    return { id: key.id, name: key.name, available: key.available };
  });
}

/** Lists names and non-secret key identifiers, never the key strings themselves. */
export function SsoNamedKeys({ token, onSelect }: { token: string; onSelect?: (id: string) => Promise<void> }) {
  const [keys, setKeys] = useState<NamedKey[] | null>(null);
  const [status, setStatus] = useState('');
  const [busy, setBusy] = useState(false);
  const refresh = async () => {
    setBusy(true);
    setStatus('');
    try { setKeys(await listKeys(token)); }
    catch { setStatus('Unable to load API keys. Sign in normally and try again.'); setKeys(null); }
    finally { setBusy(false); }
  };
  const select = async (id: string) => {
    if (!onSelect) return;
    setBusy(true);
    setStatus('');
    try { await onSelect(id); }
    catch { setStatus('This key could not authorize this service.'); }
    finally { setBusy(false); }
  };
  return (
    <section className="space-y-3" aria-label="Named API keys">
      <Button type="button" variant="outline" disabled={busy} className="w-full" onClick={() => void refresh()}>
        {busy ? 'Please wait...' : keys ? 'Refresh named API keys' : 'Show named API keys'}
      </Button>
      {status && <p role="status" className="text-sm text-muted-foreground">{status}</p>}
      {keys?.length === 0 && <p className="text-sm text-muted-foreground">No named API keys.</p>}
      {keys?.map((key) => (
        <div key={key.id} className="flex flex-wrap items-center justify-between gap-2 rounded-md border p-3">
          <div className="min-w-0 break-all">
            <p className="text-sm font-medium">{key.name || 'Unnamed key'}</p>
            <p className="text-xs text-muted-foreground">Key ID …{key.id.slice(-8)} · {key.available ? 'Available' : 'Unavailable'}</p>
          </div>
          {onSelect && <Button type="button" size="sm" disabled={busy || !key.available} onClick={() => void select(key.id)}>Use {key.name || 'key'}</Button>}
        </div>
      ))}
      {!onSelect && keys && <a className="text-sm text-primary underline" href="https://oneapi.laisky.com/" rel="noreferrer">Create or revoke keys in OneAPI</a>}
    </section>
  );
}

export function SsoAPIKeyPanel({ target, usernameSession, sessionGeneration = 0 }: { target: URL; usernameSession: string; sessionGeneration?: number }) {
  const inputRef = useRef<HTMLInputElement>(null);
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState('');
  const signIn = async (event: React.FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (busy || !inputRef.current) return;
    const key = inputRef.current.value.trim();
    inputRef.current.value = '';
    if (!key) return;
    setBusy(true);
    setStatus('');
    try { window.location.assign(await buildSsoKeyRedirect(target, key)); }
    catch { setStatus('API-key sign-in was not accepted. Check your key and retry.'); }
    finally { setBusy(false); }
  };
  const continueUsername = async () => {
    setBusy(true);
    setStatus('');
    try { window.location.assign(await buildSsoRedirectUrl(target, usernameSession)); }
    catch { setStatus('Username sign-in was not accepted.'); }
    finally { setBusy(false); }
  };
  return (
    <section className="space-y-3 rounded-md border p-4" aria-label="API-key sign-in">
      <h2 className="flex items-center gap-2 text-sm font-semibold"><KeyRound className="h-4 w-4" /> API-key sign-in</h2>
      <p className="text-xs text-muted-foreground">Authorize this service only. Your key cannot manage your SSO profile or other keys.</p>
      {status && <p role="status" className="text-sm text-muted-foreground">{status}</p>}
      <form method="post" onSubmit={(event) => void signIn(event)} className="space-y-2">
        <label htmlFor="sso-api-key" className="text-sm font-medium">API key</label>
        <Input ref={inputRef} id="sso-api-key" type="password" autoComplete="off" spellCheck={false} autoCapitalize="none" required maxLength={2048} />
        <Button type="submit" disabled={busy} className="w-full">{busy ? 'Authorizing...' : 'Sign in with API key'}</Button>
      </form>
      {usernameSession && <>
        <SsoNamedKeys key={sessionGeneration} token={usernameSession} onSelect={async (id) => window.location.assign(await buildSsoKeyRedirect(target, usernameSession, id))} />
        <Button type="button" variant="ghost" className="w-full" disabled={busy} onClick={() => void continueUsername()}>Continue without selecting a key</Button>
      </>}
    </section>
  );
}
