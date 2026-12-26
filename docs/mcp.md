# AI assistants (MCP)

Panelarr can offer a few tools to AI assistants over the [Model Context Protocol](https://modelcontextprotocol.io). It is **off by default**: until you turn it on, `/mcp` answers `404`, and nothing else depends on it.

## Turn it on

Set `PANELARR_MCP_ENABLED=true` (or start the server with `--mcp true`) and restart. The endpoint is `/mcp` on the server's address, for example `https://panelarr.example.com/mcp`.

Set `PANELARR_BASE_URL` to the public URL too: it is the only web origin the endpoint accepts (see [Security](#security)). Assistants that aren't web pages send no origin and work without it.

Then create an API key for the assistant (in the app, or `POST /api/v1/me/api-keys`). Give it the `read` scope only: the tools below need nothing more. The assistant acts as you, so it sees what you see, within your content-rating limit. A separate key for each assistant lets you revoke one without the others.

## Connect Claude Code

```sh
claude mcp add --transport http panelarr https://panelarr.example.com/mcp \
  --header "Authorization: Bearer YOUR_API_KEY"
```

To share the setup in a project's `.mcp.json` without the key in the file:

```json
{
  "mcpServers": {
    "panelarr": {
      "type": "http",
      "url": "https://panelarr.example.com/mcp",
      "headers": { "Authorization": "Bearer ${PANELARR_API_KEY}" }
    }
  }
}
```

Claude Code connects from your computer, so an address on your home network works.

## Connect claude.ai

claude.ai connects from the internet, so the server must be reachable from there over HTTPS.

1. Open the [connectors directory](https://claude.ai/customize/connectors) and add a custom connector.
2. Enter `https://panelarr.example.com/mcp` as the URL.
3. For authentication choose **API key**, or **No sign-in** with a request header: name `Authorization`, value `Bearer YOUR_API_KEY`. Where the dialog adds `Bearer` itself ("Send as: Authorization: Bearer"), enter the key alone.

The menus change from time to time; [Claude's help for custom connectors](https://claude.com/docs/connectors/custom/add-unlisted) is current. On a Team or Enterprise plan the connector's key is shared by everyone in the organization who uses it, so they all act as you.

## Other assistants

Any client that speaks Streamable HTTP and can send a fixed header works: protocol 2026-07-28 and 2025-11-25. The key goes in `Authorization: Bearer` (or `X-Api-Key`, as for the [API](api.md)). Clients that only offer OAuth can't connect yet.

## Tools

| Tool | Input | Returns |
|---|---|---|
| `search_catalogue` | up to 20 queries: `text`, and optionally `year` and `type` | for each query up to 5 entries: ID, title, year, type, status. A call has one minute: a search that runs out keeps what it found and marks the other queries |
| `get_catalogue_entries` | up to 10 entry `ids` | titles, authors, year, type, IDs at other sites, a short description |

Both only read.

## Security

- **API keys only.** Browser sessions are never accepted, and a key in the URL is ignored. An unknown, expired or revoked key, or a disabled user's, answers `401`. There are no MCP sessions, so revoking a key takes effect on the next request.
- **The API's own checks.** A tool calls the REST API inside the server with your key: the same scopes, content-rating limit, validation and request log. A key without the scope a tool needs is refused.
- **Origin.** A request with an `Origin` header is refused (`403`) unless it is the origin of `PANELARR_BASE_URL`.
- **Call rate.** Each user, over all their keys, has a budget of 120 calls, refilled at 2 a second. A request costs one, and a tool call one for each query or entry it asks for. Batched requests are refused, and one request is at most 1 MiB. Beyond that the server answers `429` with `Retry-After`, or the tool says when to try again.
- **Outside text.** Titles, names and descriptions come from metadata providers and may contain text meant to steer an assistant. They are returned only as data fields, shortened, with control and invisible characters removed. That doesn't make them trustworthy: the two tools only read, but your assistant may have other tools that don't.
- **Logs.** Every tool call, also a refused one, is logged (`mcp tool call`, `component: audit`) with the tool, user and key ID, never its input or the key.

Use HTTPS for anything beyond your own machine or a network you trust: the key travels in a header.
