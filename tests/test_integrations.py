"""Secrets, integrations, call_api guards and operator tool overrides."""
import httpx
import pytest

from dixie import secrets
from dixie import tools as T
from dixie.db import Database
from dixie.integrations import install, load_template
from dixie.rag import RAG          # imports litellm before the tests patch httpx.AsyncClient
from dixie.repo import Repo
from dixie.models import Agent, Integration


class _Env:
    """A connected repo and RAG on the test database (what the tests used the terminal app for)."""

    def __init__(self, dsn, workspace):
        self.dsn, self.workspace = dsn, workspace

    async def __aenter__(self):
        self.db = Database(self.dsn)
        await self.db.connect()
        self.repo = Repo(self.db)
        await self.repo.seed_defaults()
        self.rag = RAG(self.repo, self.workspace)
        return self

    async def __aexit__(self, *exc):
        T.OVERRIDES.clear()
        await self.db.close()

    async def reload_tool_settings(self) -> None:
        T.OVERRIDES.clear()
        T.OVERRIDES.update(await self.repo.get_tool_settings())


@pytest.fixture
def secrets_file(tmp_path, monkeypatch):
    monkeypatch.setattr(secrets, "SECRETS_FILE", tmp_path / "secrets.env")
    yield tmp_path / "secrets.env"
    for k in ("TESTAPI_KEY",):
        monkeypatch.delenv(k, raising=False)


def test_secrets_file_mode_and_masking(secrets_file):
    secrets.set_secret("TESTAPI_KEY", "sk-1234567890abcdef")
    assert oct(secrets_file.stat().st_mode & 0o777) == "0o600"
    assert secrets.list_secrets() == [("TESTAPI_KEY", "sk-…def")]
    assert secrets.get("TESTAPI_KEY") == "sk-1234567890abcdef"
    with pytest.raises(ValueError):
        secrets.set_secret("lower-case", "x")
    secrets.delete_secret("TESTAPI_KEY")
    assert secrets.list_secrets() == [] and secrets.get("TESTAPI_KEY") is None


def test_brightdata_template():
    integ, docs = load_template("brightdata")
    assert integ.base_url == "https://api.brightdata.com" and integ.secret_name == "BRIGHTDATA_API_KEY"
    assert integ.approval == "always" and docs.is_file()


async def test_call_api_auth_guard_redaction_and_approval(dsn, secrets_file, monkeypatch, tmp_path):
    seen = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen["url"] = str(request.url)
        seen["auth"] = request.headers.get("authorization")
        return httpx.Response(200, json={"echo": request.headers.get("authorization"), "ok": True})

    real_client = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient",
                        lambda *a, **kw: real_client(*a, **{**kw, "transport": httpx.MockTransport(handler)}))
    secrets.set_secret("TESTAPI_KEY", "sk-secret-value-xyz")

    async with _Env(dsn, tmp_path) as app:
        await install(app.repo, app.rag, Integration(name="testapi", base_url="https://api.test.example/v1",
                                                     secret_name="TESTAPI_KEY", approval="writes"), None)
        asked = []

        async def approve(agent, name, args):
            asked.append(name)
            return True

        agent = Agent(id=1, name="t", model=None, system_prompt="", tools=list(T.INTEGRATIONS))
        ctx = T.ToolContext(repo=app.repo, rag=app.rag, workspace=app.workspace, agent=agent,
                            default_model=None, approve=approve)

        ok, out, _ = await T.execute(ctx, "call_api", {"integration": "testapi", "method": "GET",
                                                       "path": "/items", "query": {"q": "x"}})
        assert ok, out
        assert seen["url"] == "https://api.test.example/v1/items?q=x"
        assert seen["auth"] == "Bearer sk-secret-value-xyz"
        assert "sk-secret-value-xyz" not in out and "[redacted]" in out
        assert asked == []  # GET under "writes" policy needs no approval

        ok, out, _ = await T.execute(ctx, "call_api", {"integration": "testapi", "method": "POST",
                                                       "path": "/items", "json_body": {"a": 1}})
        assert ok and asked == ["call_api:testapi"]

        for bad in ("https://evil.example/steal", "/../../other"):
            ok, out, _ = await T.execute(ctx, "call_api", {"integration": "testapi", "method": "GET", "path": bad})
            assert not ok and "base URL" in out, bad
        # a protocol-relative path is treated as a sub-path: the key still only goes to the integration's host
        ok, out, _ = await T.execute(ctx, "call_api", {"integration": "testapi", "method": "GET",
                                                       "path": "//evil.example/x"})
        assert ok and seen["url"] == "https://api.test.example/v1/evil.example/x"

        ok, out, _ = await T.execute(ctx, "list_integrations", {})
        assert "testapi" in out and "key set" in out and "sk-secret" not in out

        # operator overrides: disable a tool everywhere, then force approval on another
        await app.repo.set_tool_setting("list_integrations", enabled=False)
        await app.reload_tool_settings()
        ok, out, _ = await T.execute(ctx, "list_integrations", {})
        assert not ok and "disabled" in out
        assert "list_integrations" not in [s["function"]["name"] for s in T.schemas_for(agent.tools)]
        await app.repo.set_tool_setting("call_api", approval="always")
        await app.reload_tool_settings()
        asked.clear()
        await T.execute(ctx, "call_api", {"integration": "testapi", "method": "GET", "path": "/items"})
        assert asked == ["call_api:testapi"]
        await app.repo.set_tool_setting("call_api", approval=None)
        await app.repo.set_tool_setting("list_integrations", enabled=True)
        await app.reload_tool_settings()


async def test_semanticscholar_key_optional(dsn, secrets_file, monkeypatch, tmp_path):
    integ, docs = load_template("semanticscholar")
    assert integ.key_optional and integ.auth_header == "x-api-key" and integ.approval == "never" and docs.is_file()
    monkeypatch.delenv("SEMANTIC_SCHOLAR_API_KEY", raising=False)
    seen = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers.get("x-api-key"))
        return httpx.Response(200, json={"data": [{"title": "A paper"}]})

    real_client = httpx.AsyncClient
    monkeypatch.setattr(httpx, "AsyncClient",
                        lambda *a, **kw: real_client(*a, **{**kw, "transport": httpx.MockTransport(handler)}))
    async with _Env(dsn, tmp_path) as app:
        await install(app.repo, app.rag, integ, None)
        assert (await app.repo.get_integration("semanticscholar")).key_optional

        async def no(*a):
            return False                       # approval "never": must not be asked

        agent = Agent(id=1, name="t", model=None, system_prompt="", tools=list(T.INTEGRATIONS))
        ctx = T.ToolContext(repo=app.repo, rag=app.rag, workspace=app.workspace, agent=agent,
                            default_model=None, approve=no)
        args = {"integration": "semanticscholar", "method": "GET", "path": "/graph/v1/paper/search",
                "query": {"query": "uap", "fields": "title"}}
        ok, out, _ = await T.execute(ctx, "call_api", args)
        assert ok and "A paper" in out and seen == [None]          # no key: still works, no header
        secrets.set_secret("SEMANTIC_SCHOLAR_API_KEY", "s2-key-123")
        ok, out, _ = await T.execute(ctx, "call_api", args)
        assert ok and seen[-1] == "s2-key-123"                     # key set: sent as x-api-key
    monkeypatch.delenv("SEMANTIC_SCHOLAR_API_KEY", raising=False)
