# laisky-blog-graphql

graphql backend for laisky-blog depends on gqlgen & gin.

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)
[![Commitizen friendly](https://img.shields.io/badge/commitizen-friendly-brightgreen.svg)](http://commitizen.github.io/cz-cli/)
[![Go Report Card](https://goreportcard.com/badge/github.com/Laisky/laisky-blog-graphql)](https://goreportcard.com/report/github.com/Laisky/laisky-blog-graphql)
[![GoDoc](https://godoc.org/github.com/Laisky/laisky-blog-graphql?status.svg)](https://godoc.org/github.com/Laisky/laisky-blog-graphql)
[![Build Status](https://travis-ci.com/Laisky/laisky-blog-graphql.svg?branch=master)](https://travis-ci.com/Laisky/laisky-blog-graphql)
[![codecov](https://codecov.io/gh/Laisky/laisky-blog-graphql/branch/master/graph/badge.svg)](https://codecov.io/gh/Laisky/laisky-blog-graphql)

Example: <https://gq.laisky.com/ui/>

Introduction: <https://blog.laisky.com/p/gqlgen/>

Docs:

- SSO integration and operations manual: [docs/manual/sso.md](docs/manual/sso.md)
- Remote MCP server manual: [docs/manual/mcp.md](docs/manual/mcp.md)

Run:

```sh
go generate
go run -race main.go \
    --listen=127.0.0.1:8080 \
    --config=./docs/settings.yml \
    --debug
```

### Environment configuration

The default configuration remains `/etc/laisky-blog-graphql/settings.yml`.
Use `--config=/path/to/settings.yml` (or `-c`) to select a mandatory file,
or `--config=""` to run with environment settings only. The existing Docker
default command is unchanged; override it with `["api", "--config="]` in
Compose to opt into environment-only operation.

Set variables with the application prefix `LAISKY_BLOG_GRAPHQL_`, using
double underscores between nested key segments and retaining single underscores
inside key names. Raw variables keep their exact string values, including
multiline PEM keys. For structured values, use a double underscore immediately
after the prefix to decode JSON; this is useful for arrays and maps.

```yaml
environment:
  LAISKY_BLOG_GRAPHQL_LISTEN: "0.0.0.0:8080"
  LAISKY_BLOG_GRAPHQL_SETTINGS__DB__REDIS__ADDR: "redis:6379"
  LAISKY_BLOG_GRAPHQL_SETTINGS__SECRET: "${GRAPHQL_SECRET}"
  LAISKY_BLOG_GRAPHQL__TASKS: '["heartbeat"]'
  LAISKY_BLOG_GRAPHQL__SETTINGS__MCP__TOOLS__FILE_IO__ENABLED: "true"
command: ["api", "--config="]
```

The Compose example is illustrative, not a complete configuration. Supply the
settings required by your service and refer to
[the example settings](docs/example/config/settings.yml) for the full schema.
Inject secret values via your secret manager, not by committing them in YAML.
Explicitly changed CLI flags override environment values; environment values
override file values, which in turn override unchanged flag defaults.
Relative filesystem paths in an environment-only configuration are interpreted
from the application working directory; use absolute paths for mounted files.
An enabled debug flag or explicit environment debug override retains the
existing behavior of setting the log level to debug.

The optional raw value `LAISKY_BLOG_GRAPHQL_SETTINGS__ARWEAVE__WALLET_JSON`
can supply the Arweave JWK directly from a secret manager instead of mounting
the wallet file. Use the single underscore immediately after the prefix, so
the JWK is passed as an exact string. When this setting is supplied it takes
precedence over `settings.arweave.wallet_file`; malformed or empty values fail
startup without printing the credential. Existing file-based configuration
continues to work unchanged if it is omitted.

Build:

```sh
docker build . -t ppcelery/laisky-blog-graphql:0.3.1
```
