"""Check Luna's web panel contract in CI. No local or third-party styles."""
from html.parser import HTMLParser
from pathlib import Path
import re
import subprocess


class Panel(HTMLParser):
    def __init__(self):
        super().__init__()
        self.ids = set()
        self.links = []
        self.modes = []
        self.scripts = []
        self.in_script = False

    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        assert tag not in ("style", "nav", "header", "iframe")
        assert "style" not in a and "src" not in a
        if "id" in a:
            assert a["id"] not in self.ids
            self.ids.add(a["id"])
        if tag == "link":
            self.links.append(a["href"])
        if tag == "option":
            self.modes.append(a["value"])
        if tag == "script":
            self.in_script = True

    def handle_endtag(self, tag):
        if tag == "script":
            self.in_script = False

    def handle_data(self, data):
        if self.in_script:
            self.scripts.append(data)


html = Path(__file__).with_name("index.html").read_text(encoding="utf-8")
panel = Panel()
panel.feed(html)
assert panel.links == ["/luna-panel.css"]
assert panel.modes == ["auto", "cover", "lava", "eq", "off"]
assert not re.search(r"\.style\b|https?://|localStorage|data-theme|:root", html)
assert set(re.findall(r"byId\('([^']+)'\)", html)) <= panel.ids
assert re.findall(r"fetch\('([^']+)'", html) == [
    "/api/plugins/airplay.music-command/invoke",
    "/api/plugins/airplay.music-command/logs",
]
assert len(panel.scripts) == 1
subprocess.run(["node", "--check"], input=panel.scripts[0], text=True, check=True)
