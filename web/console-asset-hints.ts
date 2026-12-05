import { gzipSync } from 'node:zlib';
import type { Plugin } from 'vite';

import { consoleRoutePaths } from './src/lib/console-route-paths.ts';

/** Emit only small, build-owned JavaScript dependencies of eligible console pages. */
export function consoleAssetHints(): Plugin {
  return {
    name: 'console-asset-hints',
    apply: 'build',
    transformIndexHtml: {
      order: 'post',
      handler(_html, { bundle }) {
        if (!bundle) return;
        const chunks = Object.values(bundle).filter((asset) => asset.type === 'chunk');
        const find = (source: string) => chunks.find((chunk) =>
          chunk.facadeModuleId?.replaceAll('\\', '/').endsWith(source))?.fileName;

        const visit = (name: string | undefined, files: Set<string>) => {
          if (!name || files.has(name)) return;
          const chunk = bundle[name];
          if (chunk?.type !== 'chunk') return;
          files.add(name);
          chunk.imports.forEach((file) => visit(file, files));
        };

        const shell = new Set<string>();
        visit(find('/index.html'), shell);
        visit(find('/src/bootstrap.tsx'), shell);
        const hints: Record<string, string[]> = {};
        for (const [id, path] of Object.entries(consoleRoutePaths)) {
          if (id === 'inspector') continue; // Separate document and iframe; no speculation.
          const files = new Set<string>();
          visit(find(`/src/features/mcp/${id}/page.tsx`), files);
          const selected: string[] = [];
          let compressed = 0;
          let decoded = 0;
          // The route chunk goes first; a partially warmed graph is fine.
          for (const file of files) {
            if (shell.has(file) || !/^assets\/[\w.-]+-[\w-]{8}\.js$/.test(file)) continue;
            const chunk = bundle[file];
            if (chunk.type !== 'chunk') continue;
            const nextCompressed = gzipSync(chunk.code).length;
            const nextDecoded = Buffer.byteLength(chunk.code);
            if (compressed + nextCompressed > 64 * 1024 || decoded + nextDecoded > 256 * 1024) continue;
            compressed += nextCompressed;
            decoded += nextDecoded;
            selected.push('/' + file);
            if (selected.length === 4) break;
          }
          if (selected.length) hints[path] = selected;
        }
        // The runtime is required by every route. Discover it with the document
        // rather than after the entry and its dynamic bootstrap have loaded.
        // modulepreload only fetches/compiles; it does not evaluate the app.
        const shared = [chunks.find((chunk) => chunk.name === 'vendor-react')?.fileName, find('/src/bootstrap.tsx')];
        return [...shared.filter((file): file is string => Boolean(file)).map((file) => ({
          tag: 'link',
          attrs: { rel: 'modulepreload', crossorigin: true, href: '/' + file },
          injectTo: 'head' as const,
        })), {
          tag: 'script',
          attrs: { id: 'console-asset-hints', type: 'application/json' },
          children: JSON.stringify(hints).replaceAll('<', '\\u003c'),
          injectTo: 'body',
        }];
      },
    },
  };
}
