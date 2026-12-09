#!/usr/bin/env bash
# Verify the vendored package by rebuilding original Inspector sources.
set -euo pipefail
vendor="$(cd -- "$(dirname -- "$0")" && pwd -P)"
commit=c4071fed6cc2cdea668c2091d6b7f994615d3db6
source_sha256=d2ece411edaebca56ace56d525ad59df4a49d974a2a17d8c8627d0077f86f278
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
cd "$work"
curl --fail --silent --show-error --location "https://codeload.github.com/modelcontextprotocol/inspector/tar.gz/$commit" -o source.tgz
printf '%s  %s\n' "$source_sha256" source.tgz | sha256sum --check
mkdir source
tar -xzf source.tgz -C source --strip-components=1
cd source
cp -- "$vendor/package-lock.json" package-lock.json
node --input-type=module - "$vendor/pins.json" <<'JS'
import fs from 'node:fs';
const pins = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
for (const folder of ['.', 'client', 'server', 'cli']) {
  const file = folder + '/package.json';
  const manifest = JSON.parse(fs.readFileSync(file, 'utf8'));
  for (const key of ['dependencies', 'devDependencies']) {
    for (const [name, version] of Object.entries(pins)) {
      if (manifest[key] && Object.hasOwn(manifest[key], name)) manifest[key][name] = version;
    }
  }
  if (folder === '.') {
    // Do not let a narrower upstream range override supersede an exact pin.
    const inherited = Object.fromEntries(
      Object.entries(manifest.overrides ?? {}).filter(([key]) =>
        !Object.keys(pins).some(name => key.startsWith(name + '@'))),
    );
    manifest.overrides = { ...inherited, ...pins };
  }
  fs.writeFileSync(file, JSON.stringify(manifest, null, 2) + '\n');
}
JS
npm ci --ignore-scripts --no-fund --no-audit
npm audit --omit=dev --workspace=client
npm run build --workspace=client --ignore-scripts
npm pack --workspace=client --ignore-scripts --silent
cmp -- modelcontextprotocol-inspector-client-1.0.8.tgz "$vendor/inspector-client-1.0.8.tgz"
