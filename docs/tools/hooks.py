"""MkDocs hook: GitHub needs `\\|` for a pipe in the code of a table cell, Python-Markdown shows the backslash."""

import re


def on_page_content(html, **_):
    def cell(match):
        return re.sub(r"<code>.*?</code>", lambda code: code[0].replace("\\|", "|"), match[0], flags=re.S)

    return re.sub(r"<td.*?</td>", cell, html, flags=re.S)
