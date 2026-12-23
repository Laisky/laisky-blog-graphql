import { browserReporter, initializeBrowserSentry } from './lib/browser-sentry';
import { isStaleChunkError, reloadForStaleChunk, reloadPage } from './lib/chunk-recovery';
import { loadRuntimeConfig } from './lib/runtime-config';

// Initialize optional reporting before application modules execute. SDK failure still starts the app.
initializeBrowserSentry().then(async () => {
  // Keep reporting initialization first, but overlap independent network work.
  const runtimeConfig = loadRuntimeConfig();
  const { bootstrap } = await import('./bootstrap');
  await bootstrap(runtimeConfig);
}).catch((error) => {
  browserReporter.capture(error, 'bootstrap');
  if (isStaleChunkError(error)) {
    const outcome = reloadForStaleChunk();
    if (outcome !== 'reloading') {
      showBootstrapRecovery(outcome === 'offline');
    }
  }
  if (import.meta.env.DEV) console.error('Failed to initialize application', error);
});

/** Keep the agent-readable HTML visible and offer recovery without loading React or CSS. */
function showBootstrapRecovery(offline: boolean): void {
  const root = document.getElementById('root') ?? document.body;
  const alert = document.createElement('section');
  alert.setAttribute('role', 'alert');
  const text = document.createElement('p');
  text.textContent = offline
    ? 'The interactive console is unavailable while offline. Reconnect and reload this page.'
    : 'The interactive console could not load. Try reloading this page.';
  const reload = document.createElement('button');
  reload.type = 'button';
  reload.textContent = 'Reload page';
  reload.addEventListener('click', reloadPage);
  alert.append(text, reload);
  root.prepend(alert);
}
