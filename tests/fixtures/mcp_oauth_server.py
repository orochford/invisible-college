"""An MCP server that requires OAuth, with an in-memory authorization server that auto-approves.

Used to test Dixie's OAuth client end to end: discovery, dynamic client registration, PKCE code flow,
token storage and reuse. Run: python mcp_oauth_server.py <port>
"""
import secrets
import sys
import time

from mcp.server.auth.provider import (AccessToken, AuthorizationCode, AuthorizationParams, RefreshToken,
                                      construct_redirect_uri)
from mcp.server.auth.settings import AuthSettings, ClientRegistrationOptions
from mcp.server.mcpserver import MCPServer
from mcp.shared.auth import OAuthToken

PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 18766
BASE = f"http://127.0.0.1:{PORT}"


class AutoApproveProvider:
    def __init__(self):
        self.clients, self.codes, self.access, self.refresh = {}, {}, {}, {}

    async def get_client(self, client_id):
        return self.clients.get(client_id)

    async def register_client(self, client_info):
        self.clients[client_info.client_id] = client_info

    async def authorize(self, client, params: AuthorizationParams) -> str:
        code = secrets.token_urlsafe(16)
        self.codes[code] = AuthorizationCode(
            code=code, scopes=params.scopes or ["read"], expires_at=time.time() + 300, client_id=client.client_id,
            code_challenge=params.code_challenge, redirect_uri=params.redirect_uri,
            redirect_uri_provided_explicitly=params.redirect_uri_provided_explicitly, resource=params.resource)
        return construct_redirect_uri(str(params.redirect_uri), code=code, state=params.state)

    async def load_authorization_code(self, client, authorization_code):
        return self.codes.get(authorization_code)

    async def exchange_authorization_code(self, client, authorization_code):
        self.codes.pop(authorization_code.code, None)
        at, rt = "at_" + secrets.token_hex(8), "rt_" + secrets.token_hex(8)
        self.access[at] = AccessToken(token=at, client_id=client.client_id, scopes=authorization_code.scopes,
                                      expires_at=int(time.time()) + 3600, resource=authorization_code.resource)
        self.refresh[rt] = RefreshToken(token=rt, client_id=client.client_id, scopes=authorization_code.scopes)
        return OAuthToken(access_token=at, token_type="Bearer", expires_in=3600, refresh_token=rt,
                          scope=" ".join(authorization_code.scopes))

    async def load_refresh_token(self, client, refresh_token):
        return self.refresh.get(refresh_token)

    async def exchange_refresh_token(self, client, refresh_token, scopes):
        at = "at_" + secrets.token_hex(8)
        self.access[at] = AccessToken(token=at, client_id=client.client_id, scopes=scopes or refresh_token.scopes,
                                      expires_at=int(time.time()) + 3600)
        return OAuthToken(access_token=at, token_type="Bearer", expires_in=3600, refresh_token=refresh_token.token)

    async def load_access_token(self, token):
        return self.access.get(token)

    async def revoke_token(self, token):
        self.access.pop(getattr(token, "token", ""), None)


server = MCPServer(
    "dixie-oauth-test", auth_server_provider=AutoApproveProvider(),
    auth=AuthSettings(issuer_url=BASE, resource_server_url=f"{BASE}/mcp", required_scopes=["read"],
                      client_registration_options=ClientRegistrationOptions(enabled=True, valid_scopes=["read"],
                                                                            default_scopes=["read"])))


@server.tool()
def whoami() -> str:
    """Say who the caller is authenticated as."""
    return "authenticated via OAuth"


if __name__ == "__main__":
    server.run("streamable-http", host="127.0.0.1", port=PORT)
