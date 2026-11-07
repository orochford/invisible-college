"""A tiny MCP server for tests: one read-only tool and one that changes state."""
import sys

from mcp.server.mcpserver import MCPServer
from mcp.types import ToolAnnotations

server = MCPServer("dixie-test")
NOTES: list[str] = []


@server.tool(annotations=ToolAnnotations(read_only_hint=True))
def lookup(term: str) -> str:
    """Look up a term in the test glossary."""
    return {"uap": "unidentified anomalous phenomena", "aatip": "Advanced Aerospace Threat Identification Program"}.get(
        term.lower(), f"no entry for {term}")


@server.tool()
def add_note(text: str) -> str:
    """Store a note on the server."""
    NOTES.append(text)
    return f"stored note {len(NOTES)}"


if __name__ == "__main__":
    if len(sys.argv) > 2 and sys.argv[1] == "http":
        server.run("streamable-http", port=int(sys.argv[2]))
    else:
        server.run("stdio")
