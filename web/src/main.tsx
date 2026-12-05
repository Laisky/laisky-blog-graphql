import { browserReporter, initializeBrowserSentry } from './lib/browser-sentry';
import { loadRuntimeConfig } from './lib/runtime-config';

// Initialize optional reporting before application modules execute. SDK failure still starts the app.
initializeBrowserSentry().then(async () => {
  // Keep reporting initialization first, but overlap independent network work.
  const runtimeConfig = loadRuntimeConfig();
  const { bootstrap } = await import('./bootstrap');
  await bootstrap(runtimeConfig);
}).catch((error) => {
  browserReporter.capture(error, 'bootstrap');
  if (import.meta.env.DEV) console.error('Failed to initialize application', error);
});
