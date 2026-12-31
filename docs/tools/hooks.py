"""MkDocs hooks that let the pages work on GitHub and on the site."""

import re
import subprocess
import sys
from pathlib import Path

from mkdocs.exceptions import PluginError

PAGES = {"console/README.md": "console-settings.md"}


def on_pre_build(**_):
    """The page of the chart values must be the one that the chart gives now."""
    check = subprocess.run([sys.executable, Path(__file__).with_name("values.py"), "--check"], capture_output=True, text=True)
    if check.returncode:
        raise PluginError(check.stderr.strip())


def on_page_markdown(markdown, page, config, **_):
    """A link out of docs/ leads to the page with that content, or to the file in the repository."""

    def link(match):
        path, anchor = match[1], match[2] or ""
        if path in PAGES:
            return f"]({PAGES[path]}{anchor})"
        if not (Path(config.config_file_path).parent / path).exists():
            raise PluginError(f"{page.file.src_uri}: ../{path} does not exist")
        return f"]({config.repo_url}/blob/main/{path}{anchor})"

    return re.sub(r"\]\(\.\./([^)#\s]+)(#[^)\s]*)?\)", link, markdown)


def on_page_content(html, **_):
    """GitHub needs `\\|` for a pipe in the code of a table cell, Python-Markdown shows the backslash."""

    def cell(match):
        return re.sub(r"<code>.*?</code>", lambda code: code[0].replace("\\|", "|"), match[0], flags=re.S)

    return re.sub(r"<td.*?</td>", cell, html, flags=re.S)
