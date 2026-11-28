"""The slim header every web page shares: site name (back to the front page), page name, quick links, theme.

    from .web_nav import topbar, TOPBAR_CSS
    html = TOPBAR_CSS + topbar(token, "Graph", active="graph") + rest_of_page

TOPBAR_CSS is a <style> block (uses the pageview.STYLE tokens); include it once per page. The theme button cycles
auto/light/dark and is remembered in localStorage ("dixie-theme"), which the page skeleton applies before paint.
`extra` is optional HTML placed at the right (page-specific controls). Values are escaped here; `extra` is not.
"""
from __future__ import annotations

import html

# (slug, label) shown in the bar; the full list of pages is on the front page.
QUICK = [("whatsnew", "What's new"), ("library", "Library"), ("atlas", "Atlas"), ("graph", "Graph"),
         ("review", "Review"), ("chat", "Chat")]

TOPBAR_CSS = """<style>
.topbar { display: flex; align-items: center; gap: 6px 14px; flex-wrap: wrap; padding: 8px 16px;
  background: var(--band); color: var(--band-ink); border-bottom: 3px solid var(--accent-2) }
.topbar a { color: var(--band-ink); text-decoration: none }
.topbar .home { font-weight: 700; letter-spacing: .06em; text-transform: uppercase; font-size: 13px; white-space: nowrap }
.topbar .here { font-weight: 600; font-size: 15px; white-space: nowrap }
.topbar .here::before { content: "/"; opacity: .45; margin-right: 10px; font-weight: 400 }
.topbar nav { display: flex; gap: 2px; margin-left: auto; overflow-x: auto; scrollbar-width: none; max-width: 100% }
.topbar nav::-webkit-scrollbar { display: none }
.topbar nav a { font-size: 13px; padding: 3px 9px; border-radius: 12px; opacity: .8; white-space: nowrap }
.topbar nav a:hover, .topbar nav a:focus-visible { opacity: 1; background: rgba(255,255,255,.1); outline: none }
.topbar nav a.on { opacity: 1; background: var(--accent-2); color: #1b1d24 }
.topbar .extra { display: flex; gap: 8px; align-items: center; flex-wrap: wrap }
.topbar .extra a { font-size: 13px; padding: 3px 9px; border-radius: 12px; opacity: .85; white-space: nowrap }
.topbar .extra a:hover, .topbar .extra a:focus-visible { opacity: 1; background: rgba(255,255,255,.1); outline: none }
.topbar #theme { font: 12px ui-monospace, Menlo, monospace; background: none; border: 1px solid rgba(255,255,255,.25);
  color: var(--band-ink); border-radius: 4px; padding: 2px 7px; cursor: pointer; opacity: .8; white-space: nowrap }
@media (max-width: 640px) { .topbar nav { order: 3; margin-left: 0; width: 100% } }
</style>
<script>
(function () {
  var KEY = "dixie-theme", root = document.documentElement, order = ["auto", "light", "dark"];
  function get() { try { return localStorage.getItem(KEY) || "auto" } catch (e) { return "auto" } }
  function apply(v) { if (v === "auto") root.removeAttribute("data-theme"); else root.setAttribute("data-theme", v);
    var b = document.getElementById("theme"); if (b) b.textContent = "theme: " + v }
  document.addEventListener("DOMContentLoaded", function () { apply(get()) });
  document.addEventListener("click", function (e) {
    if (!e.target || e.target.id !== "theme") return;
    var v = order[(order.indexOf(get()) + 1) % 3];
    try { localStorage.setItem(KEY, v) } catch (err) {}
    apply(v);
  });
})();
</script>"""


def topbar(token: str, here: str = "", active: str = "", extra: str = "", site: str = "Invisible College") -> str:
    t = html.escape(token, quote=True)
    links = "".join(f'<a href="/{slug}?t={t}"{" class=on" if slug == active else ""}>{html.escape(label)}</a>'
                    for slug, label in QUICK)
    here_html = f'<span class="here">{html.escape(here)}</span>' if here else ""
    return (f'<header class="topbar"><a class="home" href="/?t={t}">{html.escape(site)}</a>{here_html}'
            f'<nav aria-label="Pages">{links}</nav><span class="extra">{extra}'
            f'<button id="theme" type="button">theme: auto</button></span></header>')
