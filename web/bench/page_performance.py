"""Compare two production Vite builds without contacting production or invoking tools."""
import argparse
import gzip
import json
import mimetypes
import re
import statistics
import threading
from functools import lru_cache
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright

CONSOLE = {
    "/": "Remote MCP tools for AI agents",
    "/tools/ask_user": "ask_user",
    "/tools/get_user_requests": "get_user_request",
    "/tools/web_search": "web_search",
    "/tools/web_fetch": "web_fetch",
    "/tools/extract_key_info": "extract_key_info",
    "/tools/file_io": "file_io",
    "/tools/memory": "memory",
    "/tools/call_log": "Call Log",
    "/settings": "Settings",
    "/debug": "MCP Inspector",
    "/debug/fixture": "MCP Inspector",
    "/missing": "Page not found",
}
SSO = {"/login": "Laisky SSO", "/token": "SSO JWT Token",
       "/profile": "Please sign in to view and manage your account.", "/github/callback": "GitHub callback is missing required parameters."}
CASES = ([("mcp", p, text) for p, text in CONSOLE.items()] +
         [("mcp", "/sso" + p, text) for p, text in SSO.items()] +
         [("sso", p, text) for p, text in {"/": "Laisky SSO",
                                           **SSO, "/missing": "Page not found"}.items()] +
         [("mounted", "/identity" + p, text) for p, text in {"/": "Laisky SSO",
                                                           **SSO}.items()] +
         [("mounted", "/settings", "Settings"), ("signed-in", "/profile", "fixture-account")])
MODES = {"mcp": ("/", "mcp"), "sso": ("/", "sso"), "mounted": ("/identity", "sso"),
         "signed-in": ("/", "sso")}
JS = re.compile(r"^/assets/[A-Za-z0-9_.-]+-[A-Za-z0-9_-]{8}\.js$")


@lru_cache(maxsize=1024)
def asset_bytes(path):
    return gzip.compress(path.read_bytes(), mtime=0)


def serve(dist, mode):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass

        def do_GET(self):
            path = urlsplit(self.path).path
            local = (dist / path.lstrip("/")).resolve()
            if path == "/runtime-config.json":
                basename, router = MODES[mode]
                value = {"publicBasePath": basename, "site": {"router": router},
                         "consoleTools": dict.fromkeys(
                             ("ask_user", "get_user_request", "web_search", "web_fetch",
                              "extract_key_info", "file_io", "memory"), True)}
                self.send(200, "application/json", json.dumps(value).encode())
            elif local.is_relative_to(dist) and local.is_file():
                mime = mimetypes.guess_type(path)[0] or "application/octet-stream"
                encoded = path.endswith((".js", ".css"))
                self.send(200, mime, asset_bytes(local) if encoded else local.read_bytes(), encoded)
            elif not path.startswith("/assets/"):
                self.send(200, "text/html; charset=utf-8", (dist / "index.html").read_bytes())
            else:
                self.send(404, "text/plain", b"Missing asset")

        def do_POST(self):
            body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
            if (mode == "signed-in" and self.headers.get("Authorization") == "Bearer fixture-session"
                    and b"query SsoProfile" in body):
                profile = {"uid": "1", "account": "fixture-account", "auth_methods": ["password"],
                           "password_enabled": True, "totp_enabled": False, "passkey_count": 0,
                           "passkeys": [], "github_bound": False,
                           "user": {"id": "1", "username": "fixture-user"}}
                self.send(200, "application/json", json.dumps({"data": {"UserProfile": profile}}).encode())
                return
            self.send(403, "application/json", b'{"errors":[{"message":"Fixture disallows tool calls"}]}')

        def send(self, status, mime, body, encoded=False):
            self.send_response(status)
            self.send_header("Content-Type", mime)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "public, max-age=31536000, immutable" if encoded else "no-store")
            if encoded:
                self.send_header("Content-Encoding", "gzip")
            self.end_headers()
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def setup(browser, origin, mobile, throttle):
    size = {"width": 390, "height": 844} if mobile else {"width": 1365, "height": 900}
    context = browser.new_context(viewport=size, is_mobile=mobile, has_touch=mobile)
    page = context.new_page()
    if throttle:
        network = context.new_cdp_session(page)
        network.send("Network.enable")
        network.send("Network.emulateNetworkConditions", {
            "offline": False, "latency": 120, "downloadThroughput": 250000, "uploadThroughput": 125000,
        })
    requests = []
    page.on("request", lambda req: requests.append((req.method, urlsplit(req.url).path))
            if req.url.startswith(origin + "/") else None)
    page.set_default_timeout(12000)
    return context, page, requests


def ready(page, marker):
    # The index also contains a static agent-readable copy of the overview.
    # Await an interactive React view, not the preexisting HTML heading.
    page.locator("#root main:not(#agent-readable-summary)").get_by_text(marker, exact=True).first.wait_for()


def mark_route_on_paint(page, marker):
    # Measure on the next rendered frame containing the real route, not on
    # the next Playwright polling interval or the static overview placeholder.
    script = r"""(() => {
      const marker = %s;
      function check() {
        const main = document.querySelector('#root main:not(#agent-readable-summary)');
        const text = main?.innerText.replace(/\s+/g, ' ');
        if (text?.toLowerCase().includes(marker.toLowerCase()) && main.getClientRects().length) {
          performance.mark('fixture-route-ready');
        } else {
          requestAnimationFrame(check);
        }
      }
      requestAnimationFrame(check);
    })();""" % json.dumps(marker)
    page.add_init_script(script)


def visit(browser, origin, path, marker, mobile=False, parity=False):
    context, page, requests = setup(browser, origin, mobile, not parity)
    try:
        if marker == "fixture-account":
            page.add_init_script("localStorage.setItem('laisky_sso_token', 'fixture-session')")
        mark_route_on_paint(page, marker)
        page.goto(origin + path, wait_until="domcontentloaded")
        ready(page, marker)
        if parity and path.startswith('/debug'):
            page.frame_locator('iframe[title="MCP Inspector"]').get_by_text("Connect", exact=True).first.wait_for()
            page.get_by_text("Loading MCP Inspector...", exact=True).wait_for(state="hidden")
        page.wait_for_function("performance.getEntriesByName('fixture-route-ready').length > 0")
        elapsed = page.evaluate("Math.round(performance.getEntriesByName('fixture-route-ready')[0].startTime)")
        if parity:
            page.wait_for_load_state("load")
            snapshot = page.locator("#root").evaluate("""(root) => ({
              main: root.querySelector('main').innerText.replaceAll(location.origin, '<origin>').replace(/\\s+/g, ' ').trim(),
              controls: [...root.querySelectorAll('a[href],button,input,select,textarea,iframe')]
                .map(e => [e.tagName, e.getAttribute('href'), e.getAttribute('target'),
                  e.getAttribute('aria-label'), e.getAttribute('title'), e.disabled ?? null]),
              title: document.title,
              path: location.pathname + location.search,
            })""")
            snapshot["requests"] = sorted(row for row in requests if not row[1].startswith("/assets/"))
            return snapshot
        entries = page.evaluate("""() => performance.getEntriesByType('resource').filter(e =>
            new URL(e.name).origin === location.origin && /\\.(js|css)$/.test(new URL(e.name).pathname))
          .map(e => e.encodedBodySize)""")
        return elapsed, sum(entries)
    finally:
        context.close()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("before", type=Path)
    parser.add_argument("after", type=Path)
    parser.add_argument("--chromium", required=True)
    parser.add_argument("--repeat", type=int, default=3)
    parser.add_argument("--only", nargs="+")
    args = parser.parse_args()
    assert args.repeat > 0
    servers = [[serve(dist.resolve(), mode) for mode in MODES] for dist in (args.before, args.after)]
    try:
        with sync_playwright() as p:
            browser = p.chromium.launch(executable_path=args.chromium, args=[
                "--no-sandbox", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
            ])
            print("Chromium", browser.version, flush=True)
            for mode, path, marker in CASES:
                key = f"{mode}:{path}"
                if args.only and key not in args.only:
                    continue
                origins = [f"http://127.0.0.1:{row[list(MODES).index(mode)].server_port}" for row in servers]
                for mobile in (False, True):
                    old, new = [visit(browser, origin, path, marker, mobile, parity=True) for origin in origins]
                    assert old == new, (key, mobile, old, new)
                times = [[], []]
                sizes = [[], []]
                for repeat in range(args.repeat):
                    for i in (range(2) if repeat % 2 == 0 else reversed(range(2))):
                        ms, size = visit(browser, origins[i], path, marker)
                        times[i].append(ms)
                        sizes[i].append(size)
                print(json.dumps({"case": key, "times": times, "ready_ms": list(map(statistics.median, times)),
                                  "gzip_bytes": list(map(statistics.median, sizes)), "parity": 2}), flush=True)
    finally:
        for group in servers:
            for server in group:
                server.shutdown()
                server.server_close()


if __name__ == "__main__":
    main()
