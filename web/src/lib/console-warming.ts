import { consoleRoutePaths } from './console-route-paths';

const eligiblePaths = Object.values(consoleRoutePaths).filter((path) => path !== consoleRoutePaths.inspector);
const assetPath = /^\/assets\/[\w.-]+-[\w-]{8}\.js$/;
const MAX_ASSETS = 4;
const MAX_ROUTES = 2;

/** Return the validated static hints embedded by the production build. */
function readHints(document: Document): Map<string, string[]> {
  const result = new Map<string, string[]>();
  try {
    const data = JSON.parse(document.getElementById('console-asset-hints')?.textContent ?? '') as Record<string, unknown>;
    for (const path of eligiblePaths) {
      const files = data?.[path];
      if (Array.isArray(files) && files.length > 0 && files.length <= MAX_ASSETS &&
          files.every((file) => typeof file === 'string' && assetPath.test(file))) {
        result.set(path, files);
      }
    }
  } catch {
    // Development and older builds without hints use ordinary navigation.
  }
  return result;
}

/** Warm static assets after deliberate same-tab console navigation intent. */
export function installConsoleWarming(window: Window, basename: string): () => void {
  const { document, navigator, location } = window;
  const hints = readHints(document);
  const seen = new Set<string>();
  const routes = new Set<string>();
  let pending: { link: HTMLAnchorElement; timer: number } | undefined;
  let running = false;
  let closed = false;

  function canWarm() {
    const connection = (navigator as Navigator & { connection?: { saveData?: boolean; effectiveType?: string } }).connection;
    return !closed && document.readyState === 'complete' && document.visibilityState === 'visible' &&
      navigator.onLine && !connection?.saveData && !/^(?:slow-)?2g$/.test(connection?.effectiveType ?? '');
  }

  function target(link: HTMLAnchorElement) {
    const path = link.dataset.consoleWarm ?? '';
    if (!hints.has(path) || (link.target && link.target.toLowerCase() !== '_self') ||
        link.hasAttribute('download') || link.relList.contains('external')) return;
    const url = new URL(link.href);
    if (url.origin !== location.origin || url.search || url.hash ||
        url.pathname !== (basename === '/' ? path : basename + path) ||
        url.pathname === location.pathname) return;
    return path;
  }

  async function warm(link: HTMLAnchorElement) {
    if (running || !link.isConnected || !canWarm() || seen.size >= MAX_ASSETS || routes.size >= MAX_ROUTES) return;
    const path = target(link);
    if (!path || routes.has(path)) return;
    routes.add(path);
    running = true;
    try {
      for (const file of hints.get(path) ?? []) {
        if (!canWarm() || seen.size >= MAX_ASSETS) break;
        if (seen.has(file)) continue;
        seen.add(file);
        const response = await window.fetch(file, { credentials: 'same-origin', priority: 'low', redirect: 'error' });
        if (!response.ok) break;
        await response.arrayBuffer();
      }
    } catch {
      // Speculative failure must not affect the router's import or error recovery.
    } finally {
      running = false;
    }
  }

  function markedLink(event: Event) {
    return (event.target as Element | null)?.closest?.<HTMLAnchorElement>('a[href][data-console-warm]');
  }

  function cancelDwell() {
    if (pending) window.clearTimeout(pending.timer);
    pending = undefined;
  }

  function pointerOver(event: PointerEvent) {
    if (event.pointerType !== 'mouse' || !canWarm()) return;
    const link = markedLink(event);
    if (!link || !target(link) || (event.relatedTarget instanceof Node && link.contains(event.relatedTarget))) return;
    cancelDwell();
    pending = {
      link,
      timer: window.setTimeout(() => { pending = undefined; void warm(link); }, 150),
    };
  }

  function pointerOut(event: PointerEvent) {
    const link = markedLink(event);
    if (link && pending?.link === link && !(event.relatedTarget instanceof Node && link.contains(event.relatedTarget))) {
      cancelDwell();
    }
  }

  function focusIn(event: FocusEvent) {
    const link = markedLink(event);
    if (link?.matches(':focus-visible')) void warm(link);
  }

  if (hints.size > 0) {
    document.addEventListener('pointerover', pointerOver);
    document.addEventListener('pointerout', pointerOut);
    document.addEventListener('focusin', focusIn);
  }

  return () => {
    closed = true;
    cancelDwell();
    document.removeEventListener('pointerover', pointerOver);
    document.removeEventListener('pointerout', pointerOut);
    document.removeEventListener('focusin', focusIn);
  };
}
