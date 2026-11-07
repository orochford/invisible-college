"""OSINT tools ported from SkyFall: parsing and logic, no network."""
import json

import httpx
import pytest

from dixie import osint_tools as o
from dixie import tools as toolkit

PHISH = """Received: from mail-ej1-f41.google.com (mail-ej1-f41.google.com [209.85.218.41])
\tby mx.example.org (Postfix) with ESMTPS id 4B1; Mon, 26 Oct 2026 09:00:05 +0000
Received: from [10.0.0.20] ([198.51.100.7]) by smtp.gmail.com with ESMTPSA; Mon, 26 Oct 2026 09:00:01 +0000
Authentication-Results: mx.example.org; spf=fail smtp.mailfrom=paypa1.com; dkim=none; dmarc=fail header.from=paypal.com
From: "PayPal" <service@paypal.com>
Reply-To: help@paypa1-support.com
Return-Path: <bounce@paypa1.com>
Message-ID: <abc@mail.gmail.com>
Subject: Your account is limited
"""


def test_tools_registered_and_granted():
    assert set(toolkit.OSINT) <= set(toolkit.REGISTRY)
    assert set(toolkit.OSINT) <= set(toolkit.default_tools_for("osint"))
    assert "archive_lookup" in toolkit.default_tools_for("researcher")
    assert toolkit.REGISTRY["js_secrets"].approval and toolkit.REGISTRY["archive_save"].approval
    assert not toolkit.REGISTRY["username_search"].approval
    assert toolkit.expand_tool_presets(["osint"]) == toolkit.OSINT


def test_evidence_rules_reach_osint_agents_only():
    import asyncio

    from dixie.models import Agent
    from dixie.runner import build_messages

    def system(tools):
        agent = Agent(id=1, name="a", model=None, system_prompt="x", tools=tools, use_rag=False)
        msgs, _ = asyncio.run(build_messages(agent, "hi", [], None, use_rag=False))
        return msgs[0]["content"]
    assert "[HYPOTHESIS]" in system(["username_search"])
    assert "[HYPOTHESIS]" not in system(["search_knowledge"])


def test_email_headers_flags_a_phish():
    out = o.analyze_headers(PHISH)
    assert "2 hops" in out
    assert "spf=fail" in out and "dmarc=fail" in out
    assert "Reply-To goes to paypa1-support.com" in out
    assert "Return-Path domain paypa1.com differs" in out
    assert "likely originating public IP: 198.51.100.7" not in out    # documentation range is not public
    assert "verdict: likely spoofed or phishing" in out
    assert "+4s" in out


def test_email_headers_clean_message():
    clean = ("Received: from a.example.com (a.example.com [8.8.4.4]) by mx.example.com; Mon, 26 Oct 2026 09:00:01 +0000\n"
             "Authentication-Results: mx; spf=pass; dkim=pass header.d=example.com; dmarc=pass\n"
             "DKIM-Signature: v=1; d=example.com; s=s1\nFrom: Ann <ann@example.com>\nReturn-Path: <ann@example.com>\n")
    out = o.analyze_headers(clean)
    assert "likely originating public IP: 8.8.4.4" in out
    assert "verdict: consistent" in out


def test_sherlock_rules():
    msg = {"errorType": "message", "errorMsg": ["User not found"]}
    assert o.classify_response(msg, 200, "<h1>User not found</h1>") == "available"
    assert o.classify_response(msg, 200, "<h1>torvalds</h1>") == "claimed"
    code = {"errorType": "status_code"}
    assert o.classify_response(code, 404, "") == "available"
    assert o.classify_response(code, 200, "") == "claimed"
    assert o.classify_response({"errorType": "status_code", "errorCode": [410]}, 410, "") == "available"
    assert o.classify_response({"errorType": "response_url"}, 302, "") == "available"
    assert o.classify_response(code, 200, '<span id="challenge-error-text">') == "waf"
    assert len(o.sherlock_sites()) > 400


async def test_username_search_drops_catch_all_sites(monkeypatch):
    sites = {"Real": {"errorType": "status_code", "url": "https://real.test/{}"},
             "CatchAll": {"errorType": "status_code", "url": "https://catchall.test/{}"},
             "Bad": {"errorType": "status_code", "url": "https://bad.test/{}", "regexCheck": "^[a-z]{3}$"}}
    monkeypatch.setattr(o, "sherlock_sites", lambda: sites)

    def handler(req: httpx.Request):
        if req.url.host == "real.test":
            return httpx.Response(200 if req.url.path == "/alice" else 404)
        return httpx.Response(200)
    real_client = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient", lambda **kw: real_client(transport=httpx.MockTransport(handler), **kw))
    out = await o.username_search(None, "alice")
    assert "1 account(s)" in out and "real.test/alice" in out
    assert "catchall.test" not in out and "1 sites that also 'found'" in out
    assert "1 name not allowed" in out


def test_secret_scan_and_masking():
    js = 'const k="AKIAABCDEFGHIJKLMNOP"; fetch("/api/v2/users"); db="postgres://u:p@h/db"; x="AIza' + "b" * 35 + '"'
    hits = {name for _, name, _ in o.scan_text_for_secrets(js)}
    assert {"AWS access key", "Database URI", "Google API key"} <= hits
    assert o.mask_secret("AKIAABCDEFGHIJKLMNOP") == "AKIAAB…MNOP (20 chars)"
    assert o._ENDPOINT.search(js).group(1) == "/api/v2/users"


def test_waf_detection():
    assert o.detect_waf({"server": "cloudflare", "cf-ray": "1"}) == ["cloudflare"]
    assert o.detect_waf({"x-amz-cf-id": "z"}) == ["cloudfront"]
    assert o.detect_waf({"server": "nginx"}) == []


def test_timezone_guess():
    night_utc_6_to_12 = [5] * 24
    for h in range(6, 12):
        night_utc_6_to_12[h] = 0
    assert "Americas" in o.guess_timezone(night_utc_6_to_12)
    assert o.guess_timezone([1] * 24) == "not enough activity to guess"


def test_classify_target():
    assert o.classify_target("a@b.co") == "email"
    assert o.classify_target("example.com") == "domain"
    assert o.classify_target("alice_99") == "username"


async def test_dork_suggest():
    cats = await o.dork_suggest(None)
    assert "Pages Containing Login Portals" in cats
    out = await o.dork_suggest(None, category="login", domain="https://x.example.org/path", limit=2)
    assert out.count("site:x.example.org ") == 2
    with pytest.raises(toolkit.ToolError):
        await o.dork_suggest(None, category="nope-nothing")


async def test_archive_snapshots_parses_cdx(monkeypatch):
    rows = [["timestamp", "original", "statuscode", "mimetype", "digest", "length"],
            ["20240101000832", "https://www.example.com/", "200", "text/html", "D1", "778"]]

    def handler(req):
        assert req.url.params["collapse"] == "digest" and req.url.params["from"] == "2024"
        return httpx.Response(200, text=json.dumps(rows))
    real_client = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient", lambda **kw: real_client(transport=httpx.MockTransport(handler), **kw))
    out = await o.archive_snapshots(None, "example.com", since="2024")
    assert "1 snapshot(s)" in out and "https://web.archive.org/web/20240101000832/https://www.example.com/" in out


async def test_ip_info_refuses_private():
    assert "private or reserved" in await o.ip_info(None, "192.168.1.1")
    with pytest.raises(toolkit.ToolError):
        await o.ip_info(None, "not-an-ip")
