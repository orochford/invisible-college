"""OSINT tools ported from SkyFall (MIT, Nighty3098): usernames, archives, passive domain recon,
leaks, email headers, Reddit archives, Bluesky/Mastodon and Google dorks.

Only key-free sources are on by default; optional keys (HIBP_API_KEY, OTX_API_KEY) add sources.
Every provider is best-effort: a failing source is reported in the output, never fatal.
See dixie/data/CREDITS.md.
"""
from __future__ import annotations

import asyncio
import ipaddress
import json
import os
import re
import time
from collections import Counter
from datetime import datetime, timezone
from email.parser import HeaderParser
from email.utils import parsedate_to_datetime
from functools import lru_cache
from pathlib import Path
from urllib.parse import quote, urljoin, urlparse

from .tools import ToolContext, ToolError, resolve_in_workspace, tool, truncate

DATA = Path(__file__).parent / "data"
# We say who we are; we don't pose as a browser. Sites that refuse non-browser clients are reported as such.
BROWSER_UA = "dixie-flatline/0.1 (personal research tool)"
UA = "dixie-flatline/0.1 (personal research tool)"


def _client(timeout: float = 20, ua: str = UA, **kw):
    import httpx
    return httpx.AsyncClient(timeout=timeout, follow_redirects=True,
                             headers={"User-Agent": ua, "Accept": "application/json, text/html;q=0.9, */*;q=0.5"}, **kw)


def _host(value: str) -> str:
    v = value.strip()
    if "://" in v:
        v = urlparse(v).hostname or v
    return v.strip("/").split("/")[0].split(":")[0].lower().removeprefix("*.")


def _is_public_ip(value: str) -> bool:
    try:
        return ipaddress.ip_address(value).is_global
    except ValueError:
        return False


def _ts(value) -> str:
    try:
        return datetime.fromtimestamp(int(value), tz=timezone.utc).strftime("%Y-%m-%d")
    except (TypeError, ValueError, OSError):
        return "?"


# ================================================================= usernames
WAF_MARKERS = ('<span id="challenge-error-text">', "AwsWafIntegration.forceRefreshToken", "perimeterxIdentifiers",
               "cf-browser-verification", "/cdn-cgi/challenge-platform/")


@lru_cache(maxsize=1)
def sherlock_sites() -> dict:
    return json.loads((DATA / "sherlock_sites.json").read_text())


def _fill(obj, username: str):
    if isinstance(obj, str):
        return obj.replace("{}", username)
    if isinstance(obj, dict):
        return {k: _fill(v, username) for k, v in obj.items()}
    if isinstance(obj, list):
        return [_fill(v, username) for v in obj]
    return obj


def classify_response(info: dict, status: int, text: str, final_url: str = "") -> str:
    """claimed | available | waf | unknown, by the site's Sherlock rule."""
    if any(m in text for m in WAF_MARKERS):
        return "waf"
    kinds = [info["errorType"]] if isinstance(info["errorType"], str) else list(info["errorType"])
    if any(k not in ("message", "status_code", "response_url") for k in kinds):
        return "unknown"
    state = "unknown"
    if "message" in kinds:
        msgs = info.get("errorMsg") or []
        msgs = [msgs] if isinstance(msgs, str) else msgs
        state = "available" if any(m in text for m in msgs) else "claimed"
    if "status_code" in kinds and state != "available":
        codes = info.get("errorCode")
        codes = [codes] if isinstance(codes, int) else (codes or [])
        state = "available" if status in codes or not 200 <= status < 300 else "claimed"
    if "response_url" in kinds and state != "available":
        state = "claimed" if 200 <= status < 300 else "available"
    return state


async def check_username(username: str, sites: dict | None = None, concurrency: int = 32,
                         timeout: float = 15) -> list[dict]:
    import httpx
    sites = sites if sites is not None else sherlock_sites()
    sem = asyncio.Semaphore(concurrency)

    async def one(client_follow, client_nofollow, name: str, info: dict) -> dict:
        row = {"site": name, "url": "", "state": "unknown", "nsfw": bool(info.get("isNSFW"))}
        rx = info.get("regexCheck")
        if rx and not re.search(rx, username):
            row["state"] = "illegal"
            return row
        url = _fill(info["url"], username.replace(" ", "%20"))
        row["url"] = url
        probe = _fill(info.get("urlProbe", url), username)
        kinds = [info["errorType"]] if isinstance(info["errorType"], str) else info["errorType"]
        method = info.get("request_method") or ("HEAD" if info["errorType"] == "status_code" else "GET")
        client = client_nofollow if "response_url" in kinds else client_follow
        headers = {**{k: v for k, v in (info.get("headers") or {}).items() if k.lower() != "user-agent"},
                   "User-Agent": BROWSER_UA}   # site lists may carry a browser UA; ours stays honest
        payload = _fill(info.get("request_payload"), username) if info.get("request_payload") else None
        async with sem:
            try:
                r = await client.request(method, probe, headers=headers, json=payload)
            except (httpx.HTTPError, UnicodeError, ValueError) as exc:
                row["error"] = type(exc).__name__
                return row
        row["state"] = classify_response(info, r.status_code, r.text if method != "HEAD" else "", str(r.url))
        return row

    async with httpx.AsyncClient(timeout=timeout, follow_redirects=True) as follow, \
            httpx.AsyncClient(timeout=timeout, follow_redirects=False) as nofollow:
        return await asyncio.gather(*(one(follow, nofollow, n, i) for n, i in sites.items()))


@tool("username_search", "Check which of ~480 websites have an account with this username (Sherlock rules). "
      "A hit means the profile URL exists, not that it is the same person: corroborate before linking identities.",
      {"username": {"type": "string"},
       "include_nsfw": {"type": "boolean", "description": "Also check adult sites (default false)"},
       "sites": {"type": "array", "items": {"type": "string"}, "description": "Only these site names (optional)"}},
      ["username"], summary_keys=("username",))
async def username_search(ctx: ToolContext, username: str, include_nsfw: bool = False,
                          sites: list[str] | None = None) -> str:
    username = username.strip().lstrip("@")
    if not username:
        raise ToolError("empty username")
    pool = sherlock_sites()
    if sites:
        wanted = {s.lower() for s in sites}
        pool = {k: v for k, v in pool.items() if k.lower() in wanted}
    if not include_nsfw:
        pool = {k: v for k, v in pool.items() if not v.get("isNSFW")}
    started = time.monotonic()
    # A random control name exposes sites that "find" any username (soft 404s, catch-all pages).
    import secrets as _rnd
    control = "zq" + _rnd.token_hex(6)
    rows, ctrl = await asyncio.gather(check_username(username, pool), check_username(control, pool))
    catch_all = {r["site"] for r in ctrl if r["state"] == "claimed"}
    by = Counter(r["state"] for r in rows)
    claimed = sorted((r for r in rows if r["state"] == "claimed" and r["site"] not in catch_all),
                     key=lambda r: r["site"].lower())
    out = [f"username '{username}': {len(claimed)} account(s) found on {len(rows)} sites checked "
           f"in {time.monotonic() - started:.0f}s", f"(left out: {len(catch_all)} sites that also 'found' a random "
           f"control name, {by['waf']} blocked by WAF, {by['unknown']} errors, {by['illegal']} name not allowed)", ""]
    out += [f"- {r['site']}: {r['url']}" + (" (nsfw)" if r["nsfw"] else "") for r in claimed]
    if by["waf"]:
        out.append("\nWAF-blocked (could not tell): " + ", ".join(sorted(r["site"] for r in rows if r["state"] == "waf")))
    out.append("\nA hit means the URL exists for that name, not that it is the same person; open profiles before "
               "linking identities.")
    return truncate("\n".join(out))


# ================================================================== archives
def _norm_url(url: str) -> str:
    url = url.strip()
    return url if url.startswith(("http://", "https://")) else f"https://{url}"


@tool("archive_lookup", "Is a URL archived? Closest Wayback Machine snapshot (optionally near a date) and "
      "archive.today. Use for dead links, changed pages and evidence of what a page said.",
      {"url": {"type": "string"},
       "date": {"type": "string", "description": "Optional YYYYMMDD or YYYY-MM-DD to find the snapshot closest to"}},
      ["url"], summary_keys=("url", "date"))
async def archive_lookup(ctx: ToolContext, url: str, date: str = "") -> str:
    url = _norm_url(url)
    ts = re.sub(r"\D", "", date)[:14]
    out = []
    async with _client(30) as c:
        async def wayback():
            for form in (url, url.split("://", 1)[1]):
                r = await c.get("https://archive.org/wayback/available", params={"url": form, **({"timestamp": ts} if ts else {})})
                snap = (r.json().get("archived_snapshots") or {}).get("closest") or {}
                if snap:
                    t = snap.get("timestamp", "")
                    return f"Wayback: {snap.get('url')} ({t[:4]}-{t[4:6]}-{t[6:8]}, HTTP {snap.get('status')})"
            return "Wayback: no snapshot"

        async def today():
            r = await c.get(f"https://archive.ph/newest/{url}")
            found = r.status_code == 200 and re.search(r"archive\.(ph|today|is|li|vn|fo|md)/\w{4,}", str(r.url))
            return f"archive.today: {r.url}" if found else f"archive.today: none found (HTTP {r.status_code})"

        for name, job in (("Wayback", wayback), ("archive.today", today)):
            try:
                out.append(await job())
            except Exception as exc:
                out.append(f"{name}: error {type(exc).__name__}: {exc}")
    return f"{url}\n" + "\n".join(out)


@tool("archive_snapshots", "List Wayback Machine snapshots of a URL over time, collapsed to content changes "
      "by default, so you can see when a page changed. Read one with http_get on its archive URL.",
      {"url": {"type": "string"},
       "since": {"type": "string", "description": "YYYY or YYYYMMDD (optional)"},
       "until": {"type": "string", "description": "YYYY or YYYYMMDD (optional)"},
       "limit": {"type": "integer", "description": "Default 30, max 200"},
       "changes_only": {"type": "boolean", "description": "Collapse identical captures (default true)"}},
      ["url"], summary_keys=("url", "since", "until"))
async def archive_snapshots(ctx: ToolContext, url: str, since: str = "", until: str = "", limit: int = 30,
                            changes_only: bool = True) -> str:
    params = {"url": _norm_url(url).split("://", 1)[1], "output": "json", "limit": str(min(max(limit, 1), 200)),
              "fl": "timestamp,original,statuscode,mimetype,digest,length"}
    if since:
        params["from"] = re.sub(r"\D", "", since)
    if until:
        params["to"] = re.sub(r"\D", "", until)
    if changes_only:
        params["collapse"] = "digest"
    async with _client(60) as c:
        r = await c.get("https://web.archive.org/cdx/search/cdx", params=params)
    if r.status_code != 200:
        raise ToolError(f"Wayback CDX HTTP {r.status_code}: {r.text[:200]}")
    rows = r.json() if r.text.strip() else []
    if len(rows) <= 1:
        return f"No Wayback snapshots for {url}" + (" in that range" if since or until else "")
    head, data = rows[0], rows[1:]
    lines = [f"{len(data)} snapshot(s) of {url}" + (" (content changes only)" if changes_only else "")]
    for row in data:
        d = dict(zip(head, row))
        t = d["timestamp"]
        lines.append(f"- {t[:4]}-{t[4:6]}-{t[6:8]} {t[8:10]}:{t[10:12]}  HTTP {d.get('statuscode')}  "
                     f"{d.get('length', '?')} bytes  https://web.archive.org/web/{t}/{d['original']}")
    return truncate("\n".join(lines))


@tool("archive_save", "Ask the Wayback Machine to capture a URL now (evidence preservation). Public and permanent.",
      {"url": {"type": "string"}}, ["url"], approval=True, summary_keys=("url",))
async def archive_save(ctx: ToolContext, url: str) -> str:
    url = _norm_url(url)
    async with _client(120) as c:
        r = await c.get(f"https://web.archive.org/save/{url}")
    loc = r.headers.get("content-location") or (str(r.url) if "/web/" in str(r.url) else "")
    if r.status_code >= 400 and not loc:
        raise ToolError(f"Wayback save failed: HTTP {r.status_code} {r.text[:200]}")
    return f"saved: {('https://web.archive.org' + loc) if loc.startswith('/') else loc or r.url}"


# ============================================================ domain recon
@tool("subdomains", "Passive subdomain discovery from certificate transparency (crt.sh, Cert Spotter) and passive "
      "DNS (HackerTarget, AlienVault OTX with OTX_API_KEY). Sends nothing to the target.",
      {"domain": {"type": "string"}}, ["domain"], summary_keys=("domain",))
async def subdomains(ctx: ToolContext, domain: str) -> str:
    domain = _host(domain)
    if "." not in domain:
        raise ToolError("give a domain like example.com")
    found: dict[str, set[str]] = {}
    notes = []

    def add(src: str, names):
        for n in names:
            n = n.strip().lower().removeprefix("*.").rstrip(".")
            if n == domain or n.endswith("." + domain):
                found.setdefault(n, set()).add(src)

    async with _client(45) as c:
        async def crtsh():
            for attempt in range(2):
                r = await c.get("https://crt.sh/", params={"q": f"%.{domain}", "output": "json"})
                if r.status_code == 200:
                    add("crt.sh", (n for row in r.json() for n in str(row.get("name_value", "")).split("\n")))
                    return
                await asyncio.sleep(2)
            notes.append(f"crt.sh HTTP {r.status_code}")

        async def certspotter():
            r = await c.get("https://api.certspotter.com/v1/issuances",
                            params={"domain": domain, "include_subdomains": "true", "expand": "dns_names"})
            if r.status_code == 200:
                add("certspotter", (n for row in r.json() for n in row.get("dns_names", [])))
            else:
                notes.append(f"Cert Spotter HTTP {r.status_code}")

        async def hackertarget():
            r = await c.get("https://api.hackertarget.com/hostsearch/", params={"q": domain})
            if r.status_code == 200 and "," in r.text:
                add("hackertarget", (ln.split(",")[0] for ln in r.text.splitlines()))
            elif "API count exceeded" in r.text:
                notes.append("HackerTarget daily limit reached")

        async def otx():
            key = os.environ.get("OTX_API_KEY")
            if not key:
                return
            r = await c.get(f"https://otx.alienvault.com/api/v1/indicators/domain/{domain}/passive_dns",
                            headers={"X-OTX-API-KEY": key})
            if r.status_code == 200:
                add("otx", (row.get("hostname", "") for row in r.json().get("passive_dns", [])))
            else:
                notes.append(f"OTX HTTP {r.status_code}")

        results = await asyncio.gather(crtsh(), certspotter(), hackertarget(), otx(), return_exceptions=True)
        for name, res in zip(("crt.sh", "Cert Spotter", "HackerTarget", "OTX"), results):
            if isinstance(res, Exception):
                notes.append(f"{name}: {type(res).__name__}")
    lines = [f"{len(found)} name(s) under {domain}" + (f"  [{'; '.join(notes)}]" if notes else "")]
    lines += [f"- {n}  ({', '.join(sorted(s))})" for n, s in sorted(found.items())]
    return truncate("\n".join(lines))


CDN_HINTS = ("cloudflare", "akamai", "fastly", "cloudfront", "amazon", "google", "microsoft", "azure", "vercel",
             "netlify", "incapsula", "imperva", "sucuri", "digitalocean", "ovh", "hetzner", "linode")


@tool("ip_info", "What is known about an IP without touching it: open ports, CPEs, known vulns and hostnames "
      "(Shodan InternetDB), reverse DNS, and owner/ASN/location (ipinfo.io). Flags CDN and hosting IPs, whose "
      "location says nothing about a person.",
      {"ip": {"type": "string"}}, ["ip"], summary_keys=("ip",))
async def ip_info(ctx: ToolContext, ip: str) -> str:
    ip = ip.strip()
    try:
        ipaddress.ip_address(ip)
    except ValueError as exc:
        raise ToolError("give an IP address (use dns_lookup to resolve a name first)") from exc
    if not _is_public_ip(ip):
        return f"{ip} is a private or reserved address: nothing public to look up"
    out = [ip]
    async with _client(20) as c:
        async def idb():
            r = await c.get(f"https://internetdb.shodan.io/{ip}")
            if r.status_code == 404:
                return "InternetDB: no data (never seen scanning or no open ports)"
            d = r.json()
            parts = [f"ports {', '.join(map(str, d.get('ports', []))) or '-'}"]
            if d.get("hostnames"):
                parts.append("hostnames " + ", ".join(d["hostnames"][:15]))
            if d.get("cpes"):
                parts.append("cpes " + ", ".join(d["cpes"][:10]))
            if d.get("tags"):
                parts.append("tags " + ", ".join(d["tags"]))
            if d.get("vulns"):
                parts.append(f"vulns ({len(d['vulns'])}) " + ", ".join(d["vulns"][:20]))
            return "InternetDB: " + "; ".join(parts)

        async def owner():
            token = os.environ.get("IPINFO_TOKEN")
            r = await c.get(f"https://ipinfo.io/{ip}/json", params={"token": token} if token else None)
            d = r.json()
            org = d.get("org", "?")
            cdn = any(h in org.lower() for h in CDN_HINTS)
            return (f"owner: {org}; {d.get('city', '?')}, {d.get('region', '?')}, {d.get('country', '?')}"
                    + ("  [CDN/hosting: location is the provider's, not a person's]" if cdn else ""))

        async def ptr():
            import dns.asyncresolver
            import dns.reversename
            ans = await dns.asyncresolver.resolve(dns.reversename.from_address(ip), "PTR", lifetime=8)
            return "PTR: " + ", ".join(str(a).rstrip(".") for a in ans)

        for name, res in zip(("InternetDB", "ipinfo", "PTR"),
                             await asyncio.gather(idb(), owner(), ptr(), return_exceptions=True)):
            out.append(res if isinstance(res, str) else f"{name}: {type(res).__name__}")
    return "\n".join(out)


@tool("reverse_ip", "Other domains hosted on the same IP (HackerTarget reverse IP, plus InternetDB hostnames). "
      "Shared hosting and CDNs return unrelated sites.",
      {"ip": {"type": "string"}}, ["ip"], summary_keys=("ip",))
async def reverse_ip(ctx: ToolContext, ip: str) -> str:
    ip = ip.strip()
    if not _is_public_ip(ip):
        raise ToolError("give a public IP address")
    names: dict[str, set[str]] = {}
    async with _client(25) as c:
        r = await c.get("https://api.hackertarget.com/reverseiplookup/", params={"q": ip})
        if r.status_code == 200 and "error" not in r.text.lower() and "API count" not in r.text:
            for n in r.text.split():
                names.setdefault(n.lower(), set()).add("hackertarget")
        r2 = await c.get(f"https://internetdb.shodan.io/{ip}")
        if r2.status_code == 200:
            for n in r2.json().get("hostnames", []):
                names.setdefault(n.lower(), set()).add("internetdb")
    if not names:
        return f"no domains found on {ip}"
    shown = sorted(names.items(), key=lambda kv: (len(kv[0]), kv[0]))[:150]
    note = (f" (showing 150; {len(names)} names usually means shared hosting or a CDN, so most are unrelated)"
            if len(names) > 150 else "")
    return truncate(f"{len(names)} name(s) on {ip}{note}\n" + "\n".join(f"- {n} ({', '.join(sorted(s))})" for n, s in shown))


WAF_SIGNATURES = {"cloudflare": ("cf-ray", "cloudflare"), "akamai": ("akamai", "akamaighost"),
                  "cloudfront": ("cloudfront", "x-amz-cf-id"), "fastly": ("fastly", "x-fastly"),
                  "sucuri": ("sucuri", "x-sucuri-id"), "imperva": ("imperva", "incap_ses", "x-iinfo"),
                  "fortiweb": ("fortiweb",), "barracuda": ("barracuda", "barra_counter"), "f5": ("bigip", "x-wa-info"),
                  "ddos-guard": ("ddos-guard",), "vercel": ("x-vercel-id",), "netlify": ("x-nf-request-id",)}
SECURITY_HEADERS = ("strict-transport-security", "content-security-policy", "x-frame-options",
                    "x-content-type-options", "referrer-policy", "permissions-policy")


def detect_waf(headers: dict[str, str], cookies: str = "") -> list[str]:
    blob = " ".join(f"{k}: {v}" for k, v in headers.items()).lower() + " " + cookies.lower()
    return [name for name, sigs in WAF_SIGNATURES.items() if any(s in blob for s in sigs)]


@tool("web_fingerprint", "One normal visit to a site: status, redirects, server and framework headers, CDN/WAF, "
      "missing security headers, cookies flags, robots.txt and security.txt. Touches the target lightly.",
      {"url": {"type": "string"}}, ["url"], summary_keys=("url",))
async def web_fingerprint(ctx: ToolContext, url: str) -> str:
    url = _norm_url(url)
    async with _client(20, ua=BROWSER_UA) as c:
        r = await c.get(url)
        base = f"{r.url.scheme}://{r.url.host}"
        extra = await asyncio.gather(c.get(base + "/robots.txt"), c.get(base + "/.well-known/security.txt"),
                                     return_exceptions=True)
    h = {k.lower(): v for k, v in r.headers.items()}
    chain = " → ".join([str(x.url) for x in r.history] + [str(r.url)])
    lines = [f"{url}: HTTP {r.status_code}" + (f" via {chain}" if r.history else ""),
             "server: " + ", ".join(f"{k}={h[k]}" for k in ("server", "x-powered-by", "via", "x-generator") if k in h)]
    gen = re.search(r'<meta[^>]+name=["\']generator["\'][^>]+content=["\']([^"\']+)', r.text, re.I)
    if gen:
        lines.append(f"generator: {gen.group(1)}")
    waf = detect_waf(h, h.get("set-cookie", ""))
    lines.append("CDN/WAF: " + (", ".join(waf) if waf else "none detected"))
    missing = [s for s in SECURITY_HEADERS if s not in h]
    lines.append("missing security headers: " + (", ".join(missing) or "none"))
    for ck in r.headers.get_list("set-cookie"):
        name = ck.split("=", 1)[0]
        flags = [f for f in ("secure", "httponly", "samesite") if f in ck.lower()]
        lines.append(f"cookie {name}: {', '.join(flags) or 'no Secure/HttpOnly/SameSite'}")
    for label, res in zip(("robots.txt", "security.txt"), extra):
        if isinstance(res, Exception) or res.status_code != 200 or "<html" in res.text[:200].lower():
            lines.append(f"{label}: none")
        else:
            body = res.text.strip()
            if label == "robots.txt":
                dis = [ln.split(":", 1)[1].strip() for ln in body.splitlines() if ln.lower().startswith("disallow:")]
                sm = [ln.split(":", 1)[1].strip() for ln in body.splitlines() if ln.lower().startswith("sitemap:")]
                lines.append(f"robots.txt: {len(dis)} disallow" + (f" ({', '.join(d for d in dis[:15] if d)})" if dis else "")
                             + (f"; sitemaps {', '.join(sm[:3])}" if sm else ""))
            else:
                lines.append("security.txt: " + "; ".join(ln for ln in body.splitlines()
                                                          if ln and not ln.startswith("#"))[:400])
    return "\n".join(lines)


JS_SECRET_REGEXES = [
    ("AWS access key", r"\bAKIA[0-9A-Z]{16}\b", "HIGH"),
    ("AWS secret (assigned)", r"(?i)aws_secret[^;'\"]{0,30}['\"][0-9A-Za-z/+]{40}['\"]", "HIGH"),
    ("GitHub token", r"\bgh[pousr]_[A-Za-z0-9]{36,}\b", "HIGH"),
    ("GitLab token", r"\bglpat-[A-Za-z0-9\-_]{20,}\b", "HIGH"),
    ("Stripe live secret", r"\bsk_live_[A-Za-z0-9]{16,}\b", "HIGH"),
    ("Stripe test secret", r"\bsk_test_[A-Za-z0-9]{16,}\b", "MEDIUM"),
    ("Google API key", r"\bAIza[0-9A-Za-z\-_]{35}\b", "HIGH"),
    ("Slack token", r"\bxox[apbors]-[A-Za-z0-9\-]{10,}\b", "HIGH"),
    ("Slack webhook", r"https://hooks\.slack\.com/services/T[A-Z0-9]+/B[A-Z0-9]+/\S+", "HIGH"),
    ("OpenAI-style key", r"\bsk-[A-Za-z0-9_\-]{20,}\b", "MEDIUM"),
    ("JWT", r"\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\b", "MEDIUM"),
    ("Private key block", r"-----BEGIN (?:RSA |OPENSSH |EC |DSA |PGP )?PRIVATE KEY", "HIGH"),
    ("Generic secret assignment", r"(?i)(api[_-]?key|secret|passwd|pwd|token)\s*[:=]\s*['\"][^'\"\s]{8,}['\"]", "LOW"),
    ("Database URI", r"(?:mongodb(?:\+srv)?|postgres(?:ql)?|mysql|redis)://[^\s'\"`]+", "HIGH"),
    ("S3 bucket", r"https?://[a-z0-9.\-]+\.s3[.-][a-z0-9\-]*\.amazonaws\.com\S*", "MEDIUM"),
    ("Firebase DB", r"https://[a-z0-9\-]+\.firebaseio\.com", "MEDIUM"),
]
_SECRETS = [(n, re.compile(p), s) for n, p, s in JS_SECRET_REGEXES]
_ENDPOINT = re.compile(r"[\"'](/(?:api|v\d|graphql|rest|oauth|auth|admin|internal)[A-Za-z0-9_\-./?=&%]*)[\"']")


def mask_secret(value: str) -> str:
    return value if len(value) < 12 else f"{value[:6]}…{value[-4:]} ({len(value)} chars)"


def scan_text_for_secrets(text: str) -> list[tuple[str, str, str]]:
    hits, seen = [], set()
    for name, rx, sev in _SECRETS:
        for m in rx.finditer(text):
            v = m.group(0)
            if v not in seen:
                seen.add(v)
                hits.append((sev, name, v))
    return hits


@tool("js_secrets", "Fetch a page and its JavaScript files and look for exposed keys, tokens, database URIs and "
      "API endpoints. Values are shown masked. Only for targets you are authorised to assess.",
      {"url": {"type": "string"}, "max_files": {"type": "integer", "description": "JS files to fetch (default 15)"}},
      ["url"], approval=True, summary_keys=("url",))
async def js_secrets(ctx: ToolContext, url: str, max_files: int = 15) -> str:
    url = _norm_url(url)
    async with _client(15, ua=BROWSER_UA) as c:
        page = await c.get(url)
        srcs = re.findall(r"<script[^>]+src=[\"']([^\"']+)[\"']", page.text, re.I)
        js_urls = list(dict.fromkeys(urljoin(str(page.url), s) for s in srcs))[:max(1, min(max_files, 40))]
        bodies = [("inline page", page.text)]
        for res, u in zip(await asyncio.gather(*(c.get(u) for u in js_urls), return_exceptions=True), js_urls):
            if not isinstance(res, Exception) and res.status_code == 200:
                bodies.append((u, res.text[:2_000_000]))
    findings, endpoints = [], set()
    for where, body in bodies:
        for sev, name, v in scan_text_for_secrets(body):
            findings.append(f"- [{sev}] {name}: {mask_secret(v)}  in {where}")
        endpoints.update(m.group(1) for m in _ENDPOINT.finditer(body))
    order = {"HIGH": 0, "MEDIUM": 1, "LOW": 2}
    findings.sort(key=lambda f: order.get(f[3:f.index("]")], 3))
    lines = [f"scanned {url} and {len(bodies) - 1} of {len(js_urls)} script(s): {len(findings)} possible secret(s)"]
    lines += findings or ["- none matched"]
    if endpoints:
        lines.append(f"\nAPI-like paths ({len(endpoints)}): " + ", ".join(sorted(endpoints)[:60]))
    lines.append("\nRegex matches include false positives (test keys, publishable keys, examples). Verify by hand.")
    return truncate("\n".join(lines))


# ===================================================================== leaks
_EMAIL = re.compile(r"[\w.+-]+@[\w-]+\.[\w.-]+")
_DOMAIN = re.compile(r"(?:[a-zA-Z0-9-]+\.)+[a-zA-Z]{2,}")


def classify_target(target: str) -> str:
    t = target.strip()
    return "email" if _EMAIL.fullmatch(t) else "domain" if _DOMAIN.fullmatch(t) else "username"


@tool("leak_check", "Has an email, username or domain shown up in infostealer logs (Hudson Rock, free) or breaches "
      "(Have I Been Pwned, needs HIBP_API_KEY)? Returns counts, dates and breach names, never passwords.",
      {"target": {"type": "string", "description": "email, username or domain"}},
      ["target"], summary_keys=("target",))
async def leak_check(ctx: ToolContext, target: str) -> str:
    target = target.strip()
    kind = classify_target(target)
    out = [f"{target} ({kind})"]
    async with _client(60, ua=BROWSER_UA) as c:
        try:
            r = await c.get(f"https://cavalier.hudsonrock.com/api/json/v2/osint-tools/search-by-{kind}",
                            params={kind: target})
            d = r.json() if r.status_code == 200 else {}
            if kind == "domain":
                emp, users = d.get("employees", 0), d.get("users", 0)
                tp = d.get("third_parties", 0)
                out.append(f"Hudson Rock: {emp} employee and {users} user machines infected"
                           + (f", {tp} third parties" if tp else "") + (f"; {d.get('message')}" if d.get("message") else ""))
                if d.get("last_employee_compromised") or d.get("last_user_compromised"):
                    out.append(f"  last compromised: employee {str(d.get('last_employee_compromised') or '-')[:10]}, "
                               f"user {str(d.get('last_user_compromised') or '-')[:10]}")
                if isinstance(d.get("stealerFamilies"), dict):
                    fams = sorted(((v, f) for f, v in d["stealerFamilies"].items()
                                   if f != "total" and isinstance(v, int)), reverse=True)
                    out.append("  families: " + ", ".join(f"{f} {v}" for v, f in fams[:8]))
                urls = ((d.get("data") or {}).get("employees_urls") or [])[:8]
                if urls:
                    out.append("  employee login URLs seen in logs: " + ", ".join(
                        f"{u.get('url')} ×{u.get('occurrence')}" for u in urls))
            else:
                stealers = d.get("stealers") or []
                out.append(f"Hudson Rock: {len(stealers)} infected machine(s)" if stealers
                           else f"Hudson Rock: not found ({d.get('message') or f'HTTP {r.status_code}'})")
                for s in stealers[:10]:
                    out.append(f"  - {str(s.get('date_compromised', '?'))[:10]} {s.get('stealer_family') or ''} "
                               f"{s.get('operating_system') or ''}; {s.get('total_user_services', '?')} user and "
                               f"{s.get('total_corporate_services', '?')} corporate logins")
        except Exception as exc:
            out.append(f"Hudson Rock: error {type(exc).__name__}")
        key = os.environ.get("HIBP_API_KEY")
        if kind == "email" and key:
            try:
                r = await c.get(f"https://haveibeenpwned.com/api/v3/breachedaccount/{quote(target)}",
                                params={"truncateResponse": "false"},
                                headers={"hibp-api-key": key, "User-Agent": "dixie-flatline"})
                if r.status_code == 404:
                    out.append("HIBP: not in any breach")
                elif r.status_code == 200:
                    br = r.json()
                    out.append(f"HIBP: {len(br)} breach(es)")
                    out += [f"  - {b['Name']} ({b.get('BreachDate', '?')}): {', '.join(b.get('DataClasses', [])[:6])}"
                            for b in sorted(br, key=lambda b: b.get("BreachDate", ""), reverse=True)[:20]]
                else:
                    out.append(f"HIBP: HTTP {r.status_code}")
            except Exception as exc:
                out.append(f"HIBP: error {type(exc).__name__}")
        elif kind == "email":
            out.append("HIBP: skipped (set HIBP_API_KEY with /key HIBP_API_KEY)")
    out.append("Absence means not found in these sources at query time, not that nothing leaked.")
    return "\n".join(out)


# ============================================================ email headers
_RECEIVED_FROM = re.compile(r"from\s+(\S+)(?:\s+\(([^)]*)\))?", re.I)
_RECEIVED_BY = re.compile(r"\bby\s+(\S+)", re.I)
_IP = re.compile(r"\[?((?:\d{1,3}\.){3}\d{1,3}|[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7})\]?", re.I)


def _domain_of(addr: str | None) -> str:
    m = re.search(r"@([\w.-]+)", addr or "")
    return m.group(1).lower().rstrip(">") if m else ""


def analyze_headers(raw: str) -> str:
    msg = HeaderParser().parsestr(raw.replace("\r\n", "\n"), headersonly=True)
    out = []
    for k in ("From", "Reply-To", "Return-Path", "Sender", "To", "Subject", "Date", "Message-ID"):
        if msg.get(k):
            out.append(f"{k}: {msg.get(k)}")
    hops = []
    for h in reversed(msg.get_all("Received") or []):   # oldest first
        flat = " ".join(str(h).split())
        frm = _RECEIVED_FROM.search(flat)
        by = _RECEIVED_BY.search(flat)
        ips = [ip for ip in _IP.findall(frm.group(0) if frm else "") if "." in ip or ip.count(":") >= 2]
        when = None
        if ";" in flat:
            try:
                when = parsedate_to_datetime(flat.rsplit(";", 1)[1].strip())
            except (TypeError, ValueError):
                pass
        hops.append({"from": frm.group(1) if frm else "?", "by": by.group(1) if by else "?", "ips": ips, "when": when})
    if hops:
        out.append(f"\nReceived chain ({len(hops)} hops, oldest first):")
        prev = None
        for i, hp in enumerate(hops, 1):
            delay = ""
            if hp["when"] and prev:
                try:
                    secs = (hp["when"] - prev).total_seconds()
                    delay = f"  +{secs:.0f}s" + ("  [clock skew or reordering]" if secs < 0 else "  [slow]" if secs > 600 else "")
                except TypeError:
                    pass
            prev = hp["when"] or prev
            ip_txt = ", ".join(f"{ip}{'' if _is_public_ip(ip) else ' (private)'}" for ip in hp["ips"]) or "-"
            out.append(f"  {i}. {hp['from']} → {hp['by']}  ip {ip_txt}"
                       + (f"  {hp['when'].isoformat()}" if hp["when"] else "") + delay)
        origin = next((ip for hp in hops for ip in hp["ips"] if _is_public_ip(ip)), None)
        out.append(f"likely originating public IP: {origin or 'none found'} (first public hop; webmail hides the sender's IP)")
    auth = " ".join(" ".join(str(v).split()) for v in (msg.get_all("Authentication-Results") or []))
    spf_hdr = " ".join(str(v) for v in (msg.get_all("Received-SPF") or []))
    results = {}
    for mech in ("spf", "dkim", "dmarc", "arc"):
        m = re.search(rf"\b{mech}=(\w+)", auth, re.I)
        if m:
            results[mech] = m.group(1).lower()
    if "spf" not in results and spf_hdr:
        results["spf"] = spf_hdr.split()[0].lower()
    out.append("\nauthentication: " + (", ".join(f"{k}={v}" for k, v in results.items()) or "no results recorded"))
    dkim_d = re.findall(r"\bd=([\w.-]+)", " ".join(str(v) for v in (msg.get_all("DKIM-Signature") or [])))
    from_d, rp_d, rt_d = _domain_of(msg.get("From")), _domain_of(msg.get("Return-Path")), _domain_of(msg.get("Reply-To"))
    flags = []
    if rp_d and from_d and not (rp_d == from_d or rp_d.endswith("." + from_d) or from_d.endswith("." + rp_d)):
        flags.append(f"Return-Path domain {rp_d} differs from From {from_d} (normal for mailing services, suspicious otherwise)")
    if rt_d and from_d and rt_d != from_d:
        flags.append(f"Reply-To goes to {rt_d}, not the From domain {from_d}")
    if dkim_d and from_d and not any(d == from_d or from_d.endswith("." + d) for d in dkim_d):
        flags.append(f"DKIM signed by {', '.join(dkim_d)}, not the From domain (no DMARC alignment by DKIM)")
    for mech, val in results.items():
        if val in ("fail", "softfail", "permerror", "temperror", "none"):
            flags.append(f"{mech.upper()} {val}")
    mid_d = _domain_of(msg.get("Message-ID"))
    if mid_d and from_d and from_d not in mid_d and mid_d not in from_d:
        flags.append(f"Message-ID domain {mid_d} differs from From {from_d}")
    out.append("flags:\n" + ("\n".join(f"  - {f}" for f in flags) if flags else "  - none"))
    verdict = ("likely spoofed or phishing" if any(results.get(k) == "fail" for k in ("dmarc", "spf", "dkim")) and rt_d != from_d
               else "authentication problems" if flags else "consistent")
    out.append(f"verdict: {verdict} (headers alone; the body and links need their own check)")
    return "\n".join(out)


@tool("email_headers", "Analyse raw email headers: Received chain with delays and originating IP, SPF/DKIM/DMARC, "
      "From/Reply-To/Return-Path mismatches and a verdict. Pass the header text or a .eml file in the workspace.",
      {"headers": {"type": "string", "description": "Raw headers (or the whole message)"},
       "path": {"type": "string", "description": "Or a .eml / .txt file in the workspace"}},
      [], summary_keys=("path",))
async def email_headers(ctx: ToolContext, headers: str = "", path: str = "") -> str:
    if path:
        p = resolve_in_workspace(ctx, path)
        headers = p.read_text(errors="replace")
    if not headers.strip():
        raise ToolError("give headers text or a path")
    return truncate(analyze_headers(headers))


# ==================================================================== reddit
ARCTIC = "https://arctic-shift.photon-reddit.com"
_SIGNALS = [("email", re.compile(r"\b[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}\b")),
            ("telegram", re.compile(r"(?:t\.me/|telegram:\s*@)([a-zA-Z0-9_]{5,32})\b", re.I)),
            ("btc", re.compile(r"\b(?:bc1[a-zA-HJ-NP-Z0-9]{25,59}|[13][a-km-zA-HJ-NP-Z1-9]{25,34})\b")),
            ("eth", re.compile(r"\b0x[a-fA-F0-9]{40}\b")),
            ("mention", re.compile(r"(?:^|[\s/])u/([a-zA-Z0-9_-]{3,30})"))]


async def _arctic(client, path: str, params: dict, tries: int = 4) -> list[dict]:
    last = ""
    for attempt in range(tries):
        r = await client.get(f"{ARCTIC}{path}", params=params)
        if r.status_code == 200:
            return r.json().get("data") or []
        last = f"HTTP {r.status_code}: {r.text[:150]}"
        if r.status_code in (422, 429, 500, 502, 503, 504):
            await asyncio.sleep(1.5 * (attempt + 1))
            continue
        break
    raise ToolError(f"Reddit archive: {last}")


async def _arctic_pages(client, kind: str, params: dict, max_items: int) -> list[dict]:
    out, seen, after = [], set(), params.get("after")
    while len(out) < max_items:
        page = await _arctic(client, f"/api/{kind}/search", {**params, "limit": 100, "sort": "asc",
                                                             **({"after": after} if after else {})})
        fresh = [p for p in page if p.get("id") not in seen]
        seen.update(p.get("id") for p in fresh)
        out += fresh
        if len(page) < 100 or not fresh:
            break
        after = max(int(p.get("created_utc") or 0) for p in page) + 1
        await asyncio.sleep(0.35)
    return out[:max_items]


def guess_timezone(hours: list[int]) -> str:
    """Region from the quietest 6-hour UTC window (people sleep)."""
    if sum(hours) < 30:
        return "not enough activity to guess"
    scores = [sum(hours[(s + i) % 24] for i in range(6)) for s in range(24)]
    best = min(range(24), key=scores.__getitem__)
    if max(scores) - min(scores) <= 1:
        return "no clear sleep window"
    region = ("Americas (UTC-8..-5)" if 5 <= best <= 9 else "Europe / Africa / Middle East (UTC+0..+3)"
              if best >= 22 or best <= 3 else "Asia / Oceania (UTC+7..+11)" if 14 <= best <= 20 else "unclear")
    return f"quietest 6h starts {best:02d}:00 UTC → {region}"


@tool("reddit_user", "Profile a Reddit account from the Arctic Shift archive, including removed and deleted items: "
      "activity span, top subreddits, posting hours and a timezone guess, removed content and identifiers "
      "(emails, Telegram, crypto, mentions) found in their text.",
      {"username": {"type": "string"}, "max_items": {"type": "integer", "description": "Per kind, default 1000"}},
      ["username"], summary_keys=("username",))
async def reddit_user(ctx: ToolContext, username: str, max_items: int = 1000) -> str:
    user = username.strip().removeprefix("/u/").removeprefix("u/").lstrip("@").strip("/")
    async with _client(40) as c:
        posts, comments = await asyncio.gather(
            _arctic_pages(c, "posts", {"author": user}, max_items),
            _arctic_pages(c, "comments", {"author": user}, max_items))
    items = [("post", p) for p in posts] + [("comment", p) for p in comments]
    if not items:
        return f"u/{user}: nothing in the archive (wrong name, never posted, or excluded)"
    times = sorted(int(p.get("created_utc") or 0) for _, p in items)
    subs = Counter(p.get("subreddit") for _, p in items)
    hours, days = [0] * 24, Counter()
    for _, p in items:
        dt = datetime.fromtimestamp(int(p.get("created_utc") or 0), tz=timezone.utc)
        hours[dt.hour] += 1
        days[dt.strftime("%a")] += 1
    removed = [(k, p) for k, p in items if (p.get("body") or p.get("selftext")) in ("[removed]", "[deleted]")
               or p.get("removed_by_category")]
    signals = Counter()
    for _, p in items:
        text = f"{p.get('title') or ''} {p.get('selftext') or ''} {p.get('body') or ''}"
        for kind, rx in _SIGNALS:
            for m in rx.finditer(text):
                signals[(kind, (m.group(1) if m.groups() else m.group(0)).lower())] += 1
    peak = max(hours) or 1
    lines = [f"u/{user}: {len(posts)} posts, {len(comments)} comments, {_ts(times[0])} → {_ts(times[-1])}"
             + (f" (capped at {max_items} per kind)" if max_items in (len(posts), len(comments)) else ""),
             "top subreddits: " + ", ".join(f"r/{s} {n}" for s, n in subs.most_common(15)),
             "hours (UTC): " + " ".join(f"{h:02d}{'▁▂▃▄▅▆▇█'[min(7, hours[h] * 8 // (peak + 1))]}" for h in range(24)),
             "timezone: " + guess_timezone(hours),
             "weekdays: " + ", ".join(f"{d} {days[d]}" for d in ("Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun")),
             f"removed/deleted: {len(removed)}"]
    for kind, p in removed[:8]:
        lines.append(f"  - {_ts(p.get('created_utc'))} r/{p.get('subreddit')} {kind}: "
                     f"{(p.get('title') or '')[:80]} https://www.reddit.com{p.get('permalink', '')}")
    if signals:
        lines.append("identifiers in their text: " + ", ".join(f"{k}:{v} ×{n}" for (k, v), n in signals.most_common(25)))
    lines.append("Timezone and identifiers are leads ([HYPOTHESIS]) until corroborated elsewhere.")
    return truncate("\n".join(lines))


@tool("reddit_search", "Search a subreddit's archive (Arctic Shift, includes removed posts) over a date range, "
      "optionally filtered by keywords. Good for how a topic was discussed and when. Keep the range narrow "
      "for big subreddits.",
      {"subreddit": {"type": "string"}, "since": {"type": "string", "description": "YYYY-MM-DD"},
       "until": {"type": "string", "description": "YYYY-MM-DD"},
       "keywords": {"type": "string", "description": "Words that must all appear (case-insensitive), optional"},
       "kind": {"type": "string", "enum": ["posts", "comments"], "description": "Default posts"},
       "max_items": {"type": "integer", "description": "Default 300"}},
      ["subreddit", "since", "until"], summary_keys=("subreddit", "since", "until", "keywords"))
async def reddit_search(ctx: ToolContext, subreddit: str, since: str, until: str, keywords: str = "",
                        kind: str = "posts", max_items: int = 300) -> str:
    sub = subreddit.strip().removeprefix("/r/").removeprefix("r/").strip("/")
    kind = "comments" if kind == "comments" else "posts"
    async with _client(60) as c:
        rows = await _arctic_pages(c, kind, {"subreddit": sub, "after": since, "before": until}, max(1, min(max_items, 2000)))
    words = [w.lower() for w in keywords.split()]
    hits = [p for p in rows if all(w in f"{p.get('title') or ''} {p.get('selftext') or ''} {p.get('body') or ''}".lower()
                                   for w in words)]
    hits.sort(key=lambda p: -(p.get("score") or 0))
    lines = [f"r/{sub} {kind} {since} → {until}: {len(rows)} fetched" + (f", {len(hits)} match '{keywords}'" if words else "")
             + (f" (capped at {max_items}; narrow the dates for more)" if len(rows) >= max_items else "")]
    for p in hits[:40]:
        text = p.get("title") if kind == "posts" else (p.get("body") or "")[:160].replace("\n", " ")
        flag = " [removed]" if (p.get("selftext") or p.get("body")) in ("[removed]", "[deleted]") else ""
        lines.append(f"- {_ts(p.get('created_utc'))} ▲{p.get('score', 0)} u/{p.get('author')}{flag}: {text} "
                     f"https://www.reddit.com{p.get('permalink', '')}")
    return truncate("\n".join(lines))


# ==================================================================== social
@tool("social_lookup", "Look up a handle on Bluesky and Mastodon (public APIs, no login): profile, bio, counts, "
      "creation date, links. Also searches Bluesky for similar handles.",
      {"handle": {"type": "string", "description": "e.g. alice, alice.bsky.social, @alice@mastodon.social"},
       "mastodon_instance": {"type": "string", "description": "Default mastodon.social"}},
      ["handle"], summary_keys=("handle",))
async def social_lookup(ctx: ToolContext, handle: str, mastodon_instance: str = "mastodon.social") -> str:
    h = handle.strip().lstrip("@")
    m_user, _, m_host = h.partition("@")
    out = []
    async with _client(20) as c:
        bsky_candidates = [h] if "." in h else [f"{h}.bsky.social", h]
        for cand in bsky_candidates:
            r = await c.get("https://public.api.bsky.app/xrpc/app.bsky.actor.getProfile", params={"actor": cand})
            if r.status_code == 200:
                d = r.json()
                out.append(f"Bluesky @{d.get('handle')} ({d.get('displayName') or '-'}): {d.get('followersCount', 0)} "
                           f"followers, {d.get('postsCount', 0)} posts, since {str(d.get('createdAt', '?'))[:10]}\n"
                           f"  bio: {(d.get('description') or '').strip()[:300]}\n  https://bsky.app/profile/{d.get('handle')}")
                break
        else:
            out.append("Bluesky: no exact profile")
        r = await c.get("https://public.api.bsky.app/xrpc/app.bsky.actor.searchActors", params={"q": m_user or h, "limit": 8})
        if r.status_code == 200:
            similar = [a.get("handle") for a in r.json().get("actors", []) if a.get("handle")]
            if similar:
                out.append("  similar on Bluesky: " + ", ".join(similar))
        host = (m_host or mastodon_instance).removeprefix("https://").strip("/")
        r = await c.get(f"https://{host}/api/v1/accounts/lookup", params={"acct": m_user or h})
        if r.status_code == 200:
            d = r.json()
            note = re.sub(r"<[^>]+>", " ", d.get("note") or "")
            fields = "; ".join(f"{f.get('name')}: {re.sub(r'<[^>]+>', '', f.get('value', ''))}" for f in d.get("fields", []))
            out.append(f"Mastodon @{d.get('acct')}@{host} ({d.get('display_name') or '-'}): {d.get('followers_count', 0)} "
                       f"followers, {d.get('statuses_count', 0)} posts, since {str(d.get('created_at', '?'))[:10]}\n"
                       f"  bio: {' '.join(note.split())[:300]}" + (f"\n  fields: {fields}" if fields else "")
                       + f"\n  {d.get('url')}")
        else:
            out.append(f"Mastodon ({host}): no account")
    return "\n".join(out)


# ===================================================================== dorks
@lru_cache(maxsize=1)
def ghdb() -> dict[str, list[str]]:
    return json.loads((DATA / "ghdb_dorks.json").read_text())


@tool("dork_suggest", "Google dorks from the Exploit-DB GHDB (~7,900 in 14 categories), optionally scoped to a "
      "domain with site:. Run the ones you pick with web_search. Without a category, lists the categories.",
      {"category": {"type": "string", "description": "Category name or part of it, e.g. 'login', 'passwords'"},
       "domain": {"type": "string", "description": "Optional domain to scope with site:"},
       "contains": {"type": "string", "description": "Only dorks containing this text (optional)"},
       "limit": {"type": "integer", "description": "Default 25"}},
      [], summary_keys=("category", "domain"))
async def dork_suggest(ctx: ToolContext, category: str = "", domain: str = "", contains: str = "", limit: int = 25) -> str:
    db = ghdb()
    if not category and not contains:
        return "GHDB categories:\n" + "\n".join(f"- {k} ({len(v)})" for k, v in db.items())
    cats = [k for k in db if category.lower() in k.lower()] if category else list(db)
    if not cats:
        raise ToolError(f"no category matching '{category}'; call without arguments to list them")
    pool = [d for k in cats for d in db[k] if not contains or contains.lower() in d.lower()]
    site = f"site:{_host(domain)} " if domain else ""
    lines = [f"{len(pool)} dork(s) in {', '.join(cats)}" + (f" containing '{contains}'" if contains else "")]
    lines += [f"- {site}{d}" for d in pool[:max(1, min(limit, 200))]]
    return truncate("\n".join(lines))


EVIDENCE_RULES = """\
Evidence grading (OSINT): mark each claim in findings and reports with one marker:
- [FACT] present in a tool result or source with no interpretation.
- [INFERRED] a necessary consequence of facts. Any assumption makes it a hypothesis.
- [HYPOTHESIS] needs verification; always add (basis: <specific evidence>). No basis: leave it out.
Rules: a username existing on several sites is not the same person without cross-evidence (shared email, avatar,
links between profiles, mutual contacts). IP geolocation of CDN, cloud or hosting IPs says nothing about a person's
location. Absence in a leak or archive source means "not found there at query time". Prefer archived copies
(archive_lookup) when citing pages that may change."""
