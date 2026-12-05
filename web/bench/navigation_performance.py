"""Measure deliberate Home-card navigation and check the speculative resource boundary."""
import argparse
import json
import statistics
import time
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright

from page_performance import CONSOLE, JS, ready, serve, setup


def navigate(browser, origin, target, hover, hints):
    context, page, requests = setup(browser, origin, False, True)
    try:
        page.goto(origin, wait_until="load")
        ready(page, CONSOLE["/"])
        # Keep the old and new clicks at identical visible positions and dwell.
        link = page.locator(f'main a[href="{target}"]')
        link.scroll_into_view_if_needed()
        page.mouse.move(0, 0)
        assert not set(hints).intersection(path for _, path in requests), requests
        requests.clear()
        if hover:
            link.hover()
        page.wait_for_timeout(950)
        warmed = requests.copy()
        assert all(method == "GET" and JS.fullmatch(path) for method, path in warmed), warmed
        assert len(warmed) <= 4, warmed
        if hints:
            assert all(path in hints for _, path in warmed), (warmed, hints)
        before = time.monotonic()
        link.click()
        page.wait_for_url(origin + target)
        ready(page, CONSOLE[target])
        elapsed = round((time.monotonic() - before) * 1000)
        assert not any(method != "GET" for method, _ in requests), requests
        if hints and hover:
            assert warmed and warmed[0][1] == hints[0], (target, warmed, hints)
            # A successful warm-up is reused by subsequent normal import.
            transfers = page.evaluate("""(asset) => performance.getEntriesByType('resource')
              .filter(entry => new URL(entry.name).pathname === asset && entry.transferSize > 0)
              .map(entry => entry.transferSize)""", warmed[0][1])
            assert len(transfers) == 1, (requests, transfers)
        elif not hover:
            assert not warmed, warmed
        return elapsed, len(warmed)
    finally:
        context.close()


def safe_fallback(browser, origin, hints):
    """A failed speculative asset request does not poison a later route import."""
    context, page, _ = setup(browser, origin, False, False)
    try:
        counts = []
        def fail_first(route):
            counts.append(route.request.url)
            if len(counts) == 1:
                route.abort("failed")
            else:
                route.continue_()
        page.route("**" + hints[0], fail_first)
        page.goto(origin, wait_until="load")
        ready(page, CONSOLE["/"])
        link = page.locator('main a[href="/tools/file_io"]')
        with page.expect_event("requestfailed", predicate=lambda r: r.url.endswith(hints[0])):
            link.hover()
        link.click()
        ready(page, CONSOLE["/tools/file_io"])
        assert len(counts) == 2, counts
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
    server_before, server_after = [serve(p.resolve(), "mcp") for p in (args.before, args.after)]
    origins = [f"http://127.0.0.1:{s.server_port}" for s in (server_before, server_after)]
    try:
        with sync_playwright() as p:
            browser = p.chromium.launch(executable_path=args.chromium, args=[
                "--no-sandbox", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
            ])
            with browser.new_context() as context:
                page = context.new_page()
                page.goto(origins[1])
                hints = json.loads(page.locator("#console-asset-hints").text_content())
            assert "/debug" not in hints and all(path.startswith("/tools/") or path == "/settings" for path in hints)
            safe_fallback(browser, origins[1], hints["/tools/file_io"])
            candidates = [path for path in hints if path.startswith("/tools/") and (not args.only or path in args.only)]
            for path in candidates:
                cases = [(0, False), (0, True), (1, False), (1, True)]
                from_build = [[], [], [], []]
                for step in range(args.repeat):
                    for i in (range(4) if step % 2 == 0 else reversed(range(4))):
                        build, hover = cases[i]
                        from_build[i].append(navigate(browser, origins[build], path, hover, hints[path] if build else []))
                print(json.dumps({"path": path,
                                  "conditions": ["before click", "before hover", "after click", "after hover"],
                                  "ready_ms": [statistics.median(time for time, _ in rows) for rows in from_build],
                                  "warm_requests": [[count for _, count in rows] for rows in from_build]}), flush=True)
    finally:
        server_before.shutdown()
        server_after.shutdown()
        server_before.server_close()
        server_after.server_close()


if __name__ == "__main__":
    main()
