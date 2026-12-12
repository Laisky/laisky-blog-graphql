"""Check inbound links when editing the memory plugin operator manual."""
import re
import unittest
from pathlib import Path


class TestMemoryManualLinks(unittest.TestCase):
    def test_section_links(self):
        docs = Path(__file__).resolve().parents[1] / "docs"
        manual = docs / "manual/mcp_memory_plugins.md"
        headings = re.findall(r"^#{2,6} (.+)$", manual.read_text(), re.MULTILINE)
        anchors = {re.sub(r"[^\w -]", "", h.lower()).replace(" ", "-") for h in headings}
        for source in docs.rglob("*.md"):
            for target, fragment in re.findall(r"\]\(([^()#\s]*)#([^()\s]+)\)", source.read_text()):
                if target and not target.endswith(manual.name):
                    continue
                destination = (source.parent / target).resolve() if target else source
                if destination == manual:
                    with self.subTest(source=source.relative_to(docs), fragment=fragment):
                        self.assertIn(fragment, anchors)


if __name__ == "__main__":
    unittest.main()
