import { useCallback, useEffect, useRef, useState } from 'react';
import { KeyRound } from 'lucide-react';

import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { publicApiPath } from '@/lib/api-base';
import { readStorage, writeStorage } from '@/lib/safe-storage';
import { loadSsoToken } from '@/lib/sso-session';
import { buildSsoKeyRedirect, buildSsoRedirectUrl } from '@/lib/sso-redirect';

interface NamedKey {
  id: string;
  name: string;
  available: boolean;
}

const credentialLike = (value: string) => /(?:sk-)?[A-Za-z0-9]{48}/.test(value);
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
type NamedKeyList = { keys: NamedKey[]; uid: string };
type Preferences = { preferred: string; aliases: Record<string, string> };

function preferenceKey(uid: string) { return 'sso-key-display-v1:' + uid; }
function loadPreferences(uid: string, keys: NamedKey[]): Preferences {
  const allowed = new Set(keys.map((key) => key.id));
  const available = new Set(keys.filter((key) => key.available).map((key) => key.id));
  let parsed: { preferred?: unknown; aliases?: unknown } = {};
  if (uid) {
    try { parsed = JSON.parse(readStorage(preferenceKey(uid)) || '{}') ?? {}; } catch { /* Invalid preferences are discarded. */ }
  }
  const aliases: Record<string, string> = {};
  if (parsed.aliases && typeof parsed.aliases === 'object') {
    for (const [id, alias] of Object.entries(parsed.aliases)) {
      if (allowed.has(id) && typeof alias === 'string' && alias.length <= 60 && !credentialLike(alias)) aliases[id] = alias;
    }
  }
  const preferred = typeof parsed.preferred === 'string' && available.has(parsed.preferred) ? parsed.preferred : '';
  return { preferred, aliases };
}

async function listKeys(token: string, signal: AbortSignal): Promise<NamedKeyList> {
  const response = await fetch(publicApiPath('/sso/api-key/list'), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
    body: '{}',
    cache: 'no-store', credentials: 'omit', redirect: 'error', referrerPolicy: 'no-referrer',
    signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]),
  });
  if (!response.ok) throw new Error('Unable to list named API keys.');
  const raw = await response.text();
  if (raw.length > 256_000) throw new Error('Invalid API key list.');
  const data: unknown = JSON.parse(raw);
  if (!data || typeof data !== 'object' || !('keys' in data) || !Array.isArray(data.keys) || data.keys.length > 1000) {
    throw new Error('Invalid API key list.');
  }
  const keys = data.keys.map((key: unknown) => {
    if (!key || typeof key !== 'object' || !('id' in key) || typeof key.id !== 'string' ||
        !UUID.test(key.id) ||
        !('name' in key) || typeof key.name !== 'string' || [...key.name].length > 128 ||
        !('available' in key) || typeof key.available !== 'boolean') throw new Error('Invalid API key list.');
    return { id: key.id, name: key.name, available: key.available };
  });
  const uid = 'uid' in data && typeof data.uid === 'string' && UUID.test(data.uid) ? data.uid : '';
  return { keys, uid };
}

/** Lists names and non-secret key identifiers, never the key strings themselves. */
export function SsoNamedKeys({ token, onSelect, autoLoad = false }: { token: string; onSelect?: (id: string, signal: AbortSignal) => Promise<void>; autoLoad?: boolean }) {
  const [loaded, setLoaded] = useState<{ token: string; list: NamedKeyList; preferences: Preferences } | null>(null);
  const [status, setStatus] = useState('');
  const [busy, setBusy] = useState(false);
  const controller = useRef<AbortController | null>(null);
  const selection = useRef<AbortController | null>(null);
  const current = loaded?.token === token ? loaded : null;
  const keys = current?.list.keys;
  const refresh = useCallback(async () => {
    controller.current?.abort();
    const request = new AbortController();
    controller.current = request;
    setBusy(true);
    setStatus('');
    try {
      const list = await listKeys(token, request.signal);
      if (request.signal.aborted) return;
      const preferences = loadPreferences(list.uid, list.keys);
      if (list.uid) writeStorage(preferenceKey(list.uid), JSON.stringify(preferences));
      setLoaded({ token, list, preferences });
    } catch {
      if (request.signal.aborted) return;
      setStatus('Unable to load API keys. Sign in normally and try again.');
      setLoaded(null);
    } finally { if (!request.signal.aborted) setBusy(false); }
  }, [token]);
  useEffect(() => {
    const timer = autoLoad ? window.setTimeout(() => void refresh(), 0) : undefined;
    return () => { window.clearTimeout(timer); controller.current?.abort(); selection.current?.abort(); };
  }, [autoLoad, refresh]);

  const save = (preferences: Preferences) => {
    if (!current?.list.uid) return;
    const saved = writeStorage(preferenceKey(current.list.uid), JSON.stringify(preferences));
    setLoaded({ ...current, preferences });
    setStatus(saved ? 'API key preference saved on this browser.' : 'Preference saved for this page only.');
  };
  const select = async (key: NamedKey) => {
    if (!current || !key.available) return;
    selection.current?.abort();
    const request = new AbortController();
    selection.current = request;
    setBusy(true);
    setStatus('');
    try {
      if (onSelect) await onSelect(key.id, request.signal);
      if (request.signal.aborted) return;
      if (current.list.uid) save({ ...current.preferences, preferred: key.id });
    } catch { if (!request.signal.aborted) setStatus('This key could not authorize this service.'); }
    finally { if (!request.signal.aborted) setBusy(false); }
  };
  const preferred = keys?.find((key) => key.id === current?.preferences.preferred && key.available);
  const label = (key: NamedKey) => current?.preferences.aliases[key.id] || key.name || 'Unnamed key';
  return (
    <section className="space-y-3" aria-label="Named API keys">
      {preferred && <p className="rounded-md border p-3 text-sm">Preferred API key on this browser: <strong>{label(preferred)}</strong><br /><span className="text-xs text-muted-foreground">Key ID …{preferred.id.slice(-8)}</span></p>}
      <Button type="button" variant="outline" disabled={busy} className="w-full" onClick={() => void refresh()}>
        {busy ? 'Please wait...' : keys ? 'Refresh named API keys' : 'Show named API keys'}
      </Button>
      {status && <p role="status" className="text-sm text-muted-foreground">{status}</p>}
      {keys?.length === 0 && <p className="text-sm text-muted-foreground">No named API keys.</p>}
      {keys?.map((key) => (
        <div key={key.id} className="space-y-2 rounded-md border p-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="min-w-0 break-all">
              <p className="text-sm font-medium">{label(key)}</p>
              {label(key) !== key.name && key.name && <p className="text-xs text-muted-foreground">Token name: {key.name}</p>}
              <p className="text-xs text-muted-foreground">Key ID …{key.id.slice(-8)} · {key.available ? 'Available' : 'Unavailable'}</p>
            </div>
            {(onSelect || current?.list.uid) && <Button type="button" size="sm" disabled={busy || !key.available || (!onSelect && preferred?.id === key.id)} onClick={() => void select(key)}>
              {onSelect ? 'Use ' + label(key) : preferred?.id === key.id ? 'Preferred' : 'Prefer ' + label(key)}
            </Button>}
          </div>
          {current?.list.uid && <AliasEditor key={key.id + ':' + (current.preferences.aliases[key.id] || '')}
            name={key.name || 'Unnamed key'} initial={current.preferences.aliases[key.id] || ''} busy={busy}
            onSave={(alias) => save({ ...current.preferences, aliases: { ...current.preferences.aliases, [key.id]: alias } })} />}
        </div>
      ))}
      {!onSelect && keys && <p className="text-xs text-muted-foreground">Aliases and preferred key are browser-local display preferences. They do not change existing app sessions. <a className="text-primary underline" href="https://oneapi.laisky.com/" rel="noreferrer">Create or revoke keys in OneAPI</a></p>}
    </section>
  );
}

function AliasEditor({ name, initial, busy, onSave }: { name: string; initial: string; busy: boolean; onSave: (alias: string) => void }) {
  const [value, setValue] = useState(initial);
  const alias = value.trim();
  const unsafeAlias = credentialLike(alias);
  return <form className="flex flex-wrap gap-2" onSubmit={(event) => { event.preventDefault(); if (!unsafeAlias && !busy) onSave(alias); }}>
    <Input aria-label={'Alias for ' + name} value={value} maxLength={60} placeholder="Browser-local alias" onChange={(event) => setValue(event.target.value)} className="min-w-0 flex-1" />
    <Button type="submit" variant="outline" size="sm" disabled={busy || alias === initial || unsafeAlias}>Save alias</Button>
  </form>;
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
    try {
      const redirect = await buildSsoRedirectUrl(target, usernameSession);
      if (loadSsoToken() !== usernameSession) throw new Error('Session changed.');
      window.location.assign(redirect);
    }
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
        <SsoNamedKeys key={sessionGeneration} token={usernameSession} autoLoad onSelect={async (id, signal) => {
          const redirect = await buildSsoKeyRedirect(target, usernameSession, id);
          if (signal.aborted || loadSsoToken() !== usernameSession) throw new Error('Session changed.');
          window.location.assign(redirect);
        }} />
        <Button type="button" variant="ghost" className="w-full" disabled={busy} onClick={() => void continueUsername()}>Continue without selecting a key</Button>
      </>}
    </section>
  );
}
