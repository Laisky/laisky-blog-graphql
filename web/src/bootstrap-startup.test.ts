import { describe, it, expect, vi } from 'vitest';

const fixture = vi.hoisted(() => {
  let completeSentry!: () => void;
  let completeImport!: () => void;
  return {
    capture: vi.fn(),
    config: vi.fn(() => Promise.resolve({ publicBasePath: '/test' })),
    bootstrap: vi.fn(() => Promise.resolve()),
    initialize: vi.fn(() => new Promise<void>((resolve) => { completeSentry = resolve; })),
    importModule: vi.fn(() => new Promise<void>((resolve) => { completeImport = resolve; })),
    sentryReady: () => completeSentry(),
    importReady: () => completeImport(),
  };
});

vi.mock('./lib/browser-sentry', () => ({
  browserReporter: { capture: fixture.capture }, initializeBrowserSentry: fixture.initialize,
}));
vi.mock('./lib/runtime-config', () => ({ loadRuntimeConfig: fixture.config }));
vi.mock('./bootstrap', async () => {
  await fixture.importModule();
  return { bootstrap: fixture.bootstrap };
});

describe('entry startup', () => {
  it('starts exactly one config request during bootstrap download, after reporting setup', async () => {
    await import('./main');
    expect(fixture.initialize).toHaveBeenCalledOnce();
    expect(fixture.config).not.toHaveBeenCalled();
    expect(fixture.importModule).not.toHaveBeenCalled();

    fixture.sentryReady();
    await vi.waitFor(() => expect(fixture.importModule).toHaveBeenCalledOnce());
    try {
      expect(fixture.config).toHaveBeenCalledOnce();
      expect(fixture.bootstrap).not.toHaveBeenCalled();
    } finally {
      fixture.importReady();
    }
    await vi.waitFor(() => expect(fixture.bootstrap).toHaveBeenCalledOnce());
    expect(fixture.bootstrap.mock.calls[0]).toEqual([fixture.config.mock.results[0].value]);
    expect(fixture.capture).not.toHaveBeenCalled();
  });
});
