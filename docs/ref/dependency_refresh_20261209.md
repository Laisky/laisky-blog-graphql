# December 2026 dependency refresh

The regular upgrade path stays on versions that fit the current application
interfaces. Go resolves the root module graph; pnpm resolves the web graph
with the existing supply-chain policy. No production settings or data
migration are part of this change.

## Components and compatibility

- [Go 1.27.5](https://go.dev/doc/devel/release#go1.27.5) is used by the Go
  builder and CI. It includes security fixes for JSON, MIME, and HTTP.
- [mcp-go v1.8.0](https://github.com/mark3labs/mcp-go/releases/tag/v1.8.0)
  stays on the same MCP protocol revision and fixes version-negotiation and
  legacy-session handling. The compatibility checks exercise both modern
  stateless requests and the legacy session handshake.
- [Node 24.24.0](https://nodejs.org/dist/v24.24.0/SHASUMS256.txt) is used at
  build time only. Until its
  [official Bookworm image](https://github.com/docker-library/official-images/pull/22981)
  is available, the builder installs the upstream binary and checks an exact
  per-architecture hash. The application container receives no Node runtime.
- [pnpm 12.28.0](https://github.com/pnpm/pnpm/releases/tag/v12.28.0) is the
  consistent local, CI, and Docker package-manager version. The embedded MCP
  Inspector remains a local rebuild of upstream browser assets; see the
  [rebuild instructions](../../web/vendor/mcp-inspector/README.md).

## Migration boundaries

- **go-utils and gin-middlewares:** A trial replacing all direct go-utils v6
  imports with v7 failed to compile where gin-middlewares supplies request
  loggers: the two versions' log levels are different Go types. Gin v8.1's
  [migration guide](https://github.com/Laisky/gin-middlewares/blob/v8.1.0/docs/v8-decoupling.md)
  also changes authentication and tracing ownership. Keep the existing pins
  until the application can migrate both and verify login, request context,
  alert export, password records, and stored FileIO-encryption envelopes.
- **TypeScript:** Keep 6.0.3 while the current
  [typescript-eslint parser](https://registry.npmjs.org/@typescript-eslint%2Fparser/8.75.0)
  requires TypeScript below 6.1. The Node type definitions stay on major 24
  to match the build runtime.
- **Driver and client majors:** MongoDB driver v2, OpenAI SDK v3 and Charm
  TUI v2 are API migrations, not in-place version bumps. Do not change
  BSON behavior, provider request serialization, or terminal behavior as
  an unverified side effect of refreshing the locked dependency graph.
