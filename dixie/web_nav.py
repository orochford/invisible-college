"""The app shell every web page shares: a left menu of all pages (grouped, with icons and badge counts), and a
top bar with the page name, search, page controls and the theme toggle. Markup in webassets/nav.html, styles in
webassets/topbar.html; the Go server fills the same templates.

    from .web_nav import topbar, TOPBAR_CSS
    html = TOPBAR_CSS + topbar(token, "Graph", active="graph") + rest_of_page

TOPBAR_CSS is a <style> block (uses the pageview.STYLE tokens); include it once per page. The theme button cycles
auto/light/dark and is remembered in localStorage ("dixie-theme"), which the page skeleton applies before paint.
`extra` is optional HTML placed at the right (page-specific controls). Values are escaped here; `extra` is not.
"""
from __future__ import annotations

from .assets import asset

import html


TOPBAR_CSS = asset("topbar.html")


def topbar(token: str, here: str = "", active: str = "", extra: str = "", site: str = "Invisible College") -> str:
    """The app shell: left menu (webassets/nav.html), top bar with search and theme. `active` is the menu slug
    to highlight ("home" for the front page); `extra` is unescaped HTML for page controls in the top bar."""
    site = site or "Dixie"
    return (asset("nav.html").replace("__T__", html.escape(token, quote=True)).replace("__ACTIVE__", html.escape(active))
            .replace("__SITE__", html.escape(site)).replace("__INITIAL__", html.escape(site[:1].upper()))
            .replace("__HERE__", html.escape(here)).replace("__EXTRA__", extra))
