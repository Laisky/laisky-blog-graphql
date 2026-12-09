FROM golang:1.27.5-bookworm AS gobuild

# install dependencies
RUN apt-get update \
    && apt-get install -y --no-install-recommends g++ make gcc git build-essential ca-certificates curl \
    && update-ca-certificates

ENV GO111MODULE=on
WORKDIR /app
COPY go.mod .
COPY go.sum .
RUN go mod download

# static build
ADD . .
ENV GOOS=linux
ENV GOARCH=amd64
# Only explicitly prepared shallow public metadata enters builder layers.
# An unprepared manual context remains an honestly unknown VCS build.
RUN if [ -d .docker-build-git ]; then mv .docker-build-git .git; fi \
    && go build -a -ldflags '-w -extldflags "-static"' -o main .

# build front-end assets
FROM node:24.23.0-bookworm AS webbuild

# Use the upstream security patch until its official Bookworm image is published.
# The browser assets are the only output copied from this stage.
RUN set -eu; \
    case "$(dpkg --print-architecture)" in \
      amd64) arch=x64; sha=e18f625c59096773a08eabc889e41a9b44a265478ca3ad36441b66f8216dde17 ;; \
      arm64) arch=arm64; sha=1d72b6c0f94bed300f455af7a57c373b1b899cf6768c51176b336a200db5de31 ;; \
      ppc64el) arch=ppc64le; sha=1b9c39f20f4eaa1c54b2627effd91141c9c069e57dcc395d3bfe57e62d45ef72 ;; \
      *) echo "Unsupported Node builder architecture" >&2; exit 1 ;; \
    esac; \
    archive="node-v24.24.0-linux-${arch}.tar.xz"; \
    curl -fsSL --retry 3 "https://nodejs.org/dist/v24.24.0/${archive}" -o "/tmp/${archive}"; \
    printf '%s  %s\n' "$sha" "/tmp/${archive}" | sha256sum -c -; \
    tar -xJf "/tmp/${archive}" --strip-components=1 -C /usr/local; \
    rm -f "/tmp/${archive}"; \
    test "$(node --version)" = "v24.24.0"

WORKDIR /web
RUN npm install --global pnpm@12.28.0

COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
COPY web/vendor/mcp-inspector/inspector-client-1.0.8.tgz ./vendor/mcp-inspector/
RUN pnpm install --frozen-lockfile

COPY web/ ./
# Public browser routing/configuration only; never pass upload auth tokens here.
ARG VITE_SENTRY_ENABLED
ARG VITE_SENTRY_SITE
ARG VITE_SENTRY_DSN
ARG VITE_SENTRY_ENVIRONMENT
ARG VITE_SENTRY_RELEASE
RUN pnpm build

# copy executable file, certs, and assets to a pure container
FROM debian:bookworm-slim AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates haveged \
    && update-ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY --from=gobuild /etc/ssl/certs /etc/ssl/certs
COPY --from=gobuild /app/main /app/go-graphql-srv
COPY --from=webbuild /web/dist /app/web/dist

WORKDIR /app
RUN chmod +rx -R /app && \
    adduser --disabled-password --gecos '' laisky
USER laisky

# Available commands:
#   api     - Start the GraphQL API server (default)
#   import  - Import data from external sources (e.g., Disqus comments)
#   migrate - Run database migrations
#   tui     - Launch interactive TUI (for local development, not container use)
ENTRYPOINT [ "/app/go-graphql-srv" ]
CMD [ "api", "-c", "/etc/laisky-blog-graphql/settings.yml" ]
