# Frontend page performance

## Problem and reproduction

All SPA pages paid for the same serial startup: discover React through the
bootstrap chunk, then start the runtime-configuration request when the
bootstrap module executes. The console toolbar also tried to import modules
immediately on hover, whereas the overview's tool cards did not warm
navigation at all. The startup regression reproduces the first ordering on
the reviewed baseline and verifies that exactly one configuration request
now starts while the bootstrap module is loading, after the existing
telemetry initialization.

## Solution

- Discover the two existing, shared, content-hashed JavaScript modules
  (React and bootstrap) in the document head using `modulepreload`. This
  fetches code without evaluating it. The optional browser reporter still
  initializes before the app imports and starts.
- Download the existing no-store runtime configuration concurrently with
  bootstrap. Routing, branding, feature availability, and SSO redirect
  policy still wait for the same configuration and retain the same fallbacks.
- Adapt [the Hugo prefetch case study](https://liudon.com/posts/hugo-blog-prefetch-practice/)
  to a stateful SPA. After document load, a 150 ms mouse dwell or visible
  keyboard focus can warm explicitly marked console links. The build lists
  only content-hashed, same-origin JavaScript; no document or API is
  prefetched and no module is evaluated ahead of navigation. At most four
  files, two routes, and one request at a time per document. The build
  selects at most 64 KiB gzip and 256 KiB decoded per route. Offline,
  hidden, Save-Data, and 2G contexts skip warming.
- No viewport crawl or document prerender. Unmarked, external, download,
  query/fragment, and new-tab links are excluded. Inspector, SSO pages,
  OAuth callbacks, and the server-generated GraphQL playground are not
  speculative targets. Asset failure leaves normal navigation and existing
  stale-chunk recovery in control.

## Impact after merge

No URL, redirect, auth policy, billing, API, persistence, or deployment
configuration change. The Go-served GraphQL Playground (`/ui/` under the
deployment's API prefix), static discovery/agent documents, and API endpoints
are not part of the SPA; their handlers and delivery are unchanged. The
candidate uses the same package lockfile and existing immutable asset naming
contract. No production credentials, account data, MCP tool invocations, or
transfers to telemetry services were used for the audit.

## Verify two production builds

On baseline `a3c92eb0` and the candidate, use the same dependency lockfile
and run `corepack pnpm install --frozen-lockfile` and
`corepack pnpm build --manifest --outDir /tmp/blog-before` (or
`/tmp/blog-after`) in `web`. From repository root with Python Playwright
and Chromium installed:

```sh
python web/bench/page_performance.py /tmp/blog-before /tmp/blog-after \
  --chromium /path/to/chrome-headless-shell --repeat 3
python web/bench/navigation_performance.py /tmp/blog-before /tmp/blog-after \
  --chromium /path/to/chrome-headless-shell --repeat 3
```

The fixture serves loopback only; off-origin DNS is blocked. Each sample has
a fresh Chromium context and uses 120 ms simulated RTT, 250 kB/s down, and
125 kB/s up. Before/after order alternates. Cold timing ends at the first
rendered frame with the interactive route marker, not the static overview
placeholder. Parity checks compare rendered text, controls/links,
document title, final URL, and method/path counts of non-asset requests in
desktop and touch layouts; for Inspector it also waits for the iframe's
Connect UI. The signed-in case uses a synthetic account response. Warm
timing compares identical 950 ms intent windows, verifies HTTP-cache
reuse of the destination chunk, and exercises speculation failure followed
by normal navigation. These are lab medians, not production or real-device
latency, and do not time authenticated MCP tool execution.

## Results

All 60 desktop/touch route-layout comparisons matched. Three paired cold
samples per route or route variant (30 cases total). Gzip bytes include JS
and CSS resources loaded at the route-ready checkpoint.

| Site / route | Cold ready, ms | Gzip JS/CSS bytes |
| --- | ---: | ---: |
| mcp `/` | 1379 → 1130 | 178,119 → 179,039 |
| mcp `/tools/ask_user` | 1494 → 1251 | 181,192 → 182,111 |
| mcp `/tools/get_user_requests` | 1719 → 1471 | 217,473 → 218,386 |
| mcp `/tools/web_search` | 1538 → 1296 | 183,124 → 184,039 |
| mcp `/tools/web_fetch` | 1532 → 1279 | 183,239 → 184,153 |
| mcp `/tools/extract_key_info` | 1506 → 1267 | 181,759 → 182,675 |
| mcp `/tools/file_io` | 1704 → 1569 | 206,215 → 207,138 |
| mcp `/tools/memory` | 1737 → 1474 | 196,611 → 197,533 |
| mcp `/tools/call_log` | 1521 → 1308 | 182,529 → 183,444 |
| mcp `/settings` | 1794 → 1398 | 187,061 → 187,982 |
| mcp `/debug` | 1505 → 1258 | 181,352 → 182,270 |
| mcp `/debug/fixture` | 1512 → 1263 | 181,352 → 182,270 |
| mcp `/missing` | 1355 → 1109 | 178,119 → 179,039 |
| mcp `/sso/login` | 1675 → 1468 | 188,062 → 188,983 |
| mcp `/sso/token` | 1515 → 1254 | 181,117 → 182,037 |
| mcp `/sso/profile` | 1649 → 1394 | 193,306 → 194,226 |
| mcp `/sso/github/callback` | 1504 → 1273 | 182,526 → 183,442 |
| sso `/` | 1627 → 1396 | 188,062 → 188,983 |
| sso `/login` | 1642 → 1391 | 188,062 → 188,983 |
| sso `/token` | 1486 → 1247 | 181,117 → 182,037 |
| sso `/profile` | 1618 → 1432 | 193,306 → 194,226 |
| sso `/github/callback` | 1495 → 1280 | 182,526 → 183,442 |
| sso `/missing` | 1336 → 1088 | 178,119 → 179,039 |
| mounted `/identity/` | 1669 → 1415 | 188,062 → 188,983 |
| mounted `/identity/login` | 1664 → 1388 | 188,062 → 188,983 |
| mounted `/identity/token` | 1500 → 1258 | 181,117 → 182,037 |
| mounted `/identity/profile` | 1625 → 1380 | 193,306 → 194,226 |
| mounted `/identity/github/callback` | 1496 → 1272 | 182,526 → 183,442 |
| mounted `/settings` | 1634 → 1386 | 187,061 → 187,982 |
| signed-in `/profile` | 1771 → 1535 | 193,306 → 194,226 |

Three cold navigation trials per condition for each Home tool card.
The table compares click-to-ready after the same deliberate hover;
the last column is the candidate without hovering, as a control.

| Destination | Before hover, ms | After hover, ms | After click only, ms |
| --- | ---: | ---: | ---: |
| `/tools/ask_user` | 187 | 51 | 184 |
| `/tools/get_user_requests` | 385 | 232 | 390 |
| `/tools/web_search` | 238 | 212 | 259 |
| `/tools/web_fetch` | 212 | 195 | 220 |
| `/tools/extract_key_info` | 195 | 183 | 203 |
| `/tools/file_io` | 372 | 239 | 366 |
| `/tools/memory` | 343 | 216 | 344 |
| `/tools/call_log` | 217 | 76 | 220 |

Local verification: 1,502 frontend unit tests, 24 source-map contracts,
11 existing real-browser FileIO tests, lint, TypeScript, and a production
Vite build. The optional Playwright benchmark uses fixture services only.
