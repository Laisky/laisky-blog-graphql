/**
 * Route-level code splitting for the console and SSO pages.
 *
 * Each page is reached through a dynamic import, so a first visit downloads the
 * shell plus the one page it lands on instead of every console and SSO screen.
 */
import type { ComponentType } from 'react';

import { consoleRoutePaths } from './console-route-paths';

/** ConsolePage describes one code-split console page: where it lives and how to load it. */
export interface ConsolePage {
  /** path is the router-relative URL that navigation links point at. */
  path: string;
  /** pattern is the route pattern when it differs from path, such as a splat for nested views. */
  pattern?: string;
  /** load downloads the page chunk and resolves to the page component. */
  load: () => Promise<ComponentType>;
}

/**
 * consolePages is the single registry of code-split console pages. The MCP router
 * builds its routes from it. The related paths also identify built asset hints.
 */
export const consolePages: readonly ConsolePage[] = [
  { path: consoleRoutePaths['ask-user'], load: () => import('@/features/mcp/ask-user/page').then((m) => m.AskUserPage) },
  { path: consoleRoutePaths['user-requests'], load: () => import('@/features/mcp/user-requests/page').then((m) => m.UserRequestsPage) },
  { path: consoleRoutePaths['web-search'], load: () => import('@/features/mcp/web-search/page').then((m) => m.WebSearchPage) },
  { path: consoleRoutePaths['web-fetch'], load: () => import('@/features/mcp/web-fetch/page').then((m) => m.WebFetchPage) },
  { path: consoleRoutePaths['extract-key-info'], load: () => import('@/features/mcp/extract-key-info/page').then((m) => m.ExtractKeyInfoPage) },
  { path: consoleRoutePaths['file-io'], load: () => import('@/features/mcp/file-io/page').then((m) => m.FileIOPage) },
  { path: consoleRoutePaths['memory'], load: () => import('@/features/mcp/memory/page').then((m) => m.MemoryPage) },
  { path: consoleRoutePaths['call-log'], load: () => import('@/features/mcp/call-log/page').then((m) => m.CallLogPage) },
  { path: consoleRoutePaths['settings'], load: () => import('@/features/mcp/settings/page').then((m) => m.SettingsPage) },
  { path: consoleRoutePaths['inspector'], pattern: '/debug/*', load: () => import('@/features/mcp/inspector/page').then((m) => m.InspectorPage) },
];

/** ssoPageModules maps every code-split SSO page to the dynamic import that loads it. */
export const ssoPageModules = {
  githubCallback: () => import('@/pages/sso-github-callback'),
  login: () => import('@/pages/sso-login'),
  profile: () => import('@/pages/sso-profile'),
  tokenDetails: () => import('@/pages/sso-token-details'),
} as const;

export { isStaleChunkError, reloadForStaleChunk, reloadPage, type StaleChunkRecovery, type StaleChunkReloadOptions } from './chunk-recovery';
