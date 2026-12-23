import { resolveStorage, type StorageLike } from './safe-storage';

const staleChunkRecoveryKey = 'route-chunk-recovery';
// rememberedBuildLimit bounds the guard's size. A reload loop would need the server to
// rotate through more distinct builds than this, which only that many deploys can produce.
const rememberedBuildLimit = 8;
const dynamicImportFailure =
  /Failed to fetch dynamically imported module|error loading dynamically imported module|Importing a module script failed|Unable to preload CSS/i;

/**
 * currentBuild identifies the build this document runs. In a production bundle it is the
 * URL of the content-hashed document entry, which embeds the hashed names of
 * application chunks. Reloading the same index keeps that identity.
 */
function currentBuild(): string {
  // The production document entry identifies the same build for both initial
  // and route-level failures, even when the recovery helper's own hash is stable.
  const entry = typeof document === 'undefined' ? undefined :
    document.querySelector<HTMLScriptElement>('script[type="module"][src*="/assets/"]');
  return entry?.src ?? import.meta.url;
}

/**
 * isStaleChunkError reports whether a router error came from a page chunk that
 * could not be downloaded. The browser message is the same whether a deploy removed
 * the hashed asset or the network dropped the request, so callers must not treat it
 * as proof of a deploy; reloadForStaleChunk separates the cases it can tell apart.
 */
export function isStaleChunkError(error: unknown): boolean {
  return error instanceof Error && dynamicImportFailure.test(error.message);
}

/** reloadPage reloads the document so the browser fetches the current index.html. */
export function reloadPage(): void {
  window.location.reload();
}

/**
 * StaleChunkRecovery is the outcome of a recovery attempt:
 * - 'reloading': a reload was started.
 * - 'offline': the browser reports no network, so a reload could only replace the page
 *   with the browser's own offline error; no attempt is recorded, so a later failure may retry.
 * - 'unavailable': this tab already reloaded automatically while running this build, so
 *   another reload would fetch the same build again; or session storage cannot hold the guard.
 */
export type StaleChunkRecovery = 'reloading' | 'offline' | 'unavailable';

/** StaleChunkReloadOptions injects the environment reloadForStaleChunk reads, for tests. */
export interface StaleChunkReloadOptions {
  /** storage holds the loop guard; defaults to session storage, resolved defensively. */
  storage?: Pick<StorageLike, 'getItem' | 'setItem'>;
  /** build identifies the running build; defaults to this module's chunk URL. */
  build?: string;
  /** reload starts the reload; defaults to reloadPage. */
  reload?: () => void;
  /** online reports connectivity; defaults to navigator.onLine. */
  online?: boolean;
}

/**
 * reloadForStaleChunk reloads the document so the browser fetches the current index.html
 * and its new chunk names, which is what an open tab needs after a deploy. It reloads at
 * most once per build in a tab: if the reloaded document runs the same build, reloading
 * again cannot help, however long each failing request took. It never reloads while the
 * browser reports being offline, and it never throws: blocked site data only disables
 * the automatic reload.
 */
export function reloadForStaleChunk(options: StaleChunkReloadOptions = {}): StaleChunkRecovery {
  const online = options.online ?? (typeof navigator === 'undefined' || navigator.onLine !== false);
  if (!online) {
    return 'offline';
  }
  if (!recordReloadAttempt(options.storage, options.build ?? currentBuild())) {
    return 'unavailable';
  }
  (options.reload ?? reloadPage)();
  return 'reloading';
}

/**
 * recordReloadAttempt records an automatic reload for the build and reports whether one
 * may start. It refuses when this tab already reloaded for the build, and whenever the
 * guard cannot be both read and stored, because an unrecorded reload could repeat forever
 * on a genuinely missing asset. The guard lives in session storage, which survives the
 * reload and belongs to this tab only.
 */
function recordReloadAttempt(storage: StaleChunkReloadOptions['storage'], build: string): boolean {
  try {
    const guard = storage ?? resolveStorage('session');
    if (!guard) {
      return false;
    }
    const attempted = parseAttemptedBuilds(guard.getItem(staleChunkRecoveryKey));
    if (attempted.includes(build)) {
      return false;
    }
    guard.setItem(staleChunkRecoveryKey, JSON.stringify([...attempted, build].slice(-rememberedBuildLimit)));
    return true;
  } catch {
    return false;
  }
}

/**
 * parseAttemptedBuilds decodes the stored guard. A missing or malformed value counts as no
 * prior attempt; the next recorded attempt overwrites it with a well-formed list.
 */
function parseAttemptedBuilds(raw: string | null): string[] {
  if (!raw) {
    return [];
  }
  try {
    const parsed: unknown = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.filter((entry): entry is string => typeof entry === 'string') : [];
  } catch {
    return [];
  }
}
